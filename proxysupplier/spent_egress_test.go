package proxysupplier_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/baditaflorin/go-common/egressproxy"
	"github.com/baditaflorin/go-common/proxysupplier"
)

// planProxy is the fake upstream proxy of one plan. It tunnels or answers, or refuses with 402.
type planProxy struct {
	srv      *httptest.Server
	user     string
	spent    atomic.Bool
	connects atomic.Int64
	plains   atomic.Int64
}

func newPlanProxy(t *testing.T, user string) *planProxy {
	t.Helper()
	p := &planProxy{user: user}
	p.srv = httptest.NewServer(p)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *planProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte(p.user+":secret")) {
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		p.connects.Add(1)
	} else {
		p.plains.Add(1)
	}
	if p.spent.Load() {
		w.Header().Set(proxysupplier.WebshareErrorReasonHeader, "client_connect_out_of_bandwidth")
		w.WriteHeader(http.StatusPaymentRequired)
		return
	}
	if r.Method != http.MethodConnect {
		fmt.Fprint(w, p.user)
		return
	}
	target, err := net.DialTimeout("tcp", r.Host, 2*time.Second)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		_ = target.Close()
		return
	}
	_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	go func() { _, _ = io.Copy(target, rw.Reader); _ = target.Close() }()
	_, _ = io.Copy(conn, target)
	_ = conn.Close()
}

// planSupplier builds, the way a service does, a webshare_multi supplier with the pools
// "legacy-dc" and "quality-dc", legacy preferred through the environment.
func planSupplier(t *testing.T, legacy, quality *planProxy) proxysupplier.Supplier {
	t.Helper()
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy := legacy
		if r.URL.Query().Get("plan_id") == "2002" {
			proxy = quality
		}
		host, port, _ := net.SplitHostPort(proxy.srv.Listener.Addr().String())
		n, _ := strconv.Atoi(port)
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{
			{"username": proxy.user, "password": "secret", "proxy_address": host, "port": n, "valid": true},
		}})
	}))
	t.Cleanup(catalog.Close)
	proxysupplier.UseWebshareCatalogForTest(t, catalog.URL)

	dir := t.TempDir()
	var pools []proxysupplier.WebsharePoolConfig
	for id, plan := range map[string]string{"legacy-dc": "1001", "quality-dc": "2002"} {
		key := filepath.Join(dir, id+".key")
		if err := os.WriteFile(key, []byte("key-"+id), 0o600); err != nil {
			t.Fatal(err)
		}
		pools = append(pools, proxysupplier.WebsharePoolConfig{ID: id, AccountID: id, Class: proxysupplier.PoolClassDC, PlanID: plan, APIKeyFile: key})
	}
	file, err := json.Marshal(proxysupplier.WebsharePoolsConfig{Pools: pools})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "pools.json")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	supplier := proxysupplier.NewFromConfig(proxysupplier.Config{
		Supplier: "webshare_multi", WebsharePoolsFile: path,
		WebsharePoolPriority: "legacy-dc=1,quality-dc=2",
	})
	t.Cleanup(supplier.(interface{ Close() }).Close)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ready := 0
		for _, pool := range proxysupplier.WebsharePools(supplier) {
			ready += pool.Eligible
		}
		if ready == 2 {
			return supplier
		}
		if time.Now().After(deadline) {
			t.Fatal("catalogs not loaded")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func startEgress(t *testing.T, supplier proxysupplier.Supplier) (*egressproxy.Proxy, *prometheus.Registry) {
	t.Helper()
	cfg := egressproxy.DefaultConfig()
	cfg.Supplier = supplier
	cfg.Guard = func(context.Context, string, string) error { return nil }
	cfg.Registerer = prometheus.NewRegistry()
	p, err := egressproxy.Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p, cfg.Registerer.(*prometheus.Registry)
}

// tunnel opens a CONNECT tunnel through the proxy to target and returns the status.
func tunnel(t *testing.T, p *egressproxy.Proxy, target string) int {
	t.Helper()
	conn, err := net.DialTimeout("tcp", p.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode
}

func spentPools(supplier proxysupplier.Supplier) string {
	var spent []string
	for _, state := range proxysupplier.WebsharePoolsSnapshot(supplier) {
		if state.Spent {
			spent = append(spent, state.PoolID)
		}
	}
	return strings.Join(spent, ",")
}

func attempts(t *testing.T, reg *prometheus.Registry, result string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "egressproxy_upstream_attempts_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			if m.GetLabel()[0].GetValue() == result {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func targetListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

func TestEgressProxyFailsOverFromASpentPlanOnConnect(t *testing.T) {
	legacy, quality := newPlanProxy(t, "legacy"), newPlanProxy(t, "quality")
	supplier := planSupplier(t, legacy, quality)
	p, reg := startEgress(t, supplier)
	target := targetListener(t)

	legacy.spent.Store(true)
	for range 3 {
		if status := tunnel(t, p, target); status != http.StatusOK {
			t.Fatalf("status = %d, want every request served by the other plan", status)
		}
	}
	if legacy.connects.Load() != 1 || quality.connects.Load() != 3 {
		t.Fatalf("connects = %d legacy, %d quality: the spent plan must be asked once", legacy.connects.Load(), quality.connects.Load())
	}
	if got := spentPools(supplier); got != "legacy-dc" {
		t.Fatalf("spent pools = %q", got)
	}
	if got := attempts(t, reg, "payment_required"); got != 1 {
		t.Fatalf("payment_required attempts = %v", got)
	}
}

func TestEgressProxyWithBothPlansSpentRelaysThe402AndRecovers(t *testing.T) {
	legacy, quality := newPlanProxy(t, "legacy"), newPlanProxy(t, "quality")
	supplier := planSupplier(t, legacy, quality)
	p, _ := startEgress(t, supplier)
	target := targetListener(t)

	legacy.spent.Store(true)
	quality.spent.Store(true)
	if status := tunnel(t, p, target); status != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", status)
	}
	if legacy.connects.Load() != 1 || quality.connects.Load() != 1 {
		t.Fatalf("connects = %d and %d, want one each", legacy.connects.Load(), quality.connects.Load())
	}
	// Still tried, and one renewed plan is enough: no restart.
	quality.spent.Store(false)
	if status := tunnel(t, p, target); status != http.StatusOK {
		t.Fatalf("status = %d after a plan was renewed", status)
	}
	// Its success ends its mark, so the next request goes straight to it.
	asked := legacy.connects.Load()
	if status := tunnel(t, p, target); status != http.StatusOK || legacy.connects.Load() != asked {
		t.Fatalf("status = %d, legacy asked %d more times", status, legacy.connects.Load()-asked)
	}
	if got := spentPools(supplier); got != "legacy-dc" {
		t.Fatalf("spent pools = %q", got)
	}
}

func TestEgressProxyFailsOverOnPlainHTTPOnlyWhenSafe(t *testing.T) {
	legacy, quality := newPlanProxy(t, "legacy"), newPlanProxy(t, "quality")
	supplier := planSupplier(t, legacy, quality)
	p, _ := startEgress(t, supplier)
	via, err := url.Parse(p.URL())
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(via), DisableKeepAlives: true}, Timeout: 5 * time.Second}
	legacy.spent.Store(true)

	resp, err := client.Get("http://target.example/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "quality" {
		t.Fatalf("GET: %d %q", resp.StatusCode, body)
	}
	if got := spentPools(supplier); got != "legacy-dc" {
		t.Fatalf("spent pools = %q", got)
	}

	// A POST that meets a spent plan is not sent twice: the caller gets the 402.
	quality.spent.Store(true)
	legacy.spent.Store(false)
	before := legacy.plains.Load() + quality.plains.Load()
	resp, err = client.Post("http://target.example/", "text/plain", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired || legacy.plains.Load()+quality.plains.Load() != before+1 {
		t.Fatalf("POST: %d after %d sends", resp.StatusCode, legacy.plains.Load()+quality.plains.Load()-before)
	}
}
