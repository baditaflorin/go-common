package egressproxy

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baditaflorin/go-common/proxysupplier"
)

// The 402 paths for suppliers without pools. The webshare_multi pool failover is tested in
// proxysupplier (spent_egress_test.go), which can build a supplier over fake upstreams.

const spentReason = "client_connect_out_of_bandwidth"

func spentUpstream(t *testing.T, user string) *fakeUpstream {
	t.Helper()
	f := newFakeUpstream(t, user, fakePass)
	f.setConnectStatus(http.StatusPaymentRequired)
	f.setPlainAnswer(http.StatusPaymentRequired, spentReason)
	return f
}

func TestConnect402GoesToAnotherAccount(t *testing.T) {
	spent := spentUpstream(t, "account-a")
	good := newFakeUpstream(t, "account-b", fakePass)
	echo := newEchoServer(t)
	sup := newSupplier(spent.url(), good.url())
	p := startProxy(t, func(c *Config) { c.Supplier = sup })

	c, resp, br := connectVia(t, p.Addr(), echo.addr())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want the other account to serve the tunnel", resp.StatusCode)
	}
	echoOnce(t, c, br, "moved")
	if marks := sup.Marks(); len(marks) != 1 || marks[0] != (mark{good.addr(), true}) {
		t.Fatalf("marks = %v, want only the success: a 402 is no verdict on the exit IP", marks)
	}
	waitMetric(t, p.reg, "egressproxy_upstream_attempts_total", map[string]string{"result": "payment_required"}, 1)
	waitMetric(t, p.reg, "egressproxy_upstream_attempts_total", map[string]string{"result": "ok"}, 1)
}

func TestConnect402IsNotRetriedWithoutAnotherAccount(t *testing.T) {
	for name, sameAccountTwice := range map[string]bool{"one upstream": false, "another address of the same account": true} {
		t.Run(name, func(t *testing.T) {
			first := spentUpstream(t, "account-a")
			urls := []string{first.url()}
			var second *fakeUpstream
			if sameAccountTwice {
				second = spentUpstream(t, "account-a")
				urls = append(urls, second.url())
			}
			echo := newEchoServer(t)
			sup := newSupplier(urls...)
			p := startProxy(t, func(c *Config) { c.Supplier = sup })

			_, resp, _ := connectVia(t, p.Addr(), echo.addr())
			if resp.StatusCode != http.StatusPaymentRequired {
				t.Fatalf("status = %d, want the 402 relayed", resp.StatusCode)
			}
			if first.requests() != 1 || (second != nil && second.requests() != 0) {
				t.Fatalf("the spent account was asked again")
			}
			if marks := sup.Marks(); len(marks) != 0 {
				t.Fatalf("marks = %v, want none", marks)
			}
			waitMetric(t, p.reg, "egressproxy_requests_total", reqLabels("connect", "upstream_error"), 1)
		})
	}
}

func TestConnect402FromEveryAccountIsRelayedAfterOneTryEach(t *testing.T) {
	a, b, third := spentUpstream(t, "account-a"), spentUpstream(t, "account-b"), spentUpstream(t, "account-c")
	echo := newEchoServer(t)
	sup := newSupplier(a.url(), b.url(), third.url())
	p := startProxy(t, func(c *Config) { c.Supplier = sup })

	_, resp, _ := connectVia(t, p.Addr(), echo.addr())
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", resp.StatusCode)
	}
	if a.requests() != 1 || b.requests() != 1 || third.requests() != 0 {
		t.Fatalf("requests = %d/%d/%d, want the two attempts a supplier without pools gets", a.requests(), b.requests(), third.requests())
	}
}

// Inside a tunnel every answer is the target's, whatever it says.
func TestTargets402ThroughATunnelIsNotTheProxys(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Webshare-Error-Reason", spentReason)
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	defer target.Close()
	up := newFakeUpstream(t, "account-a", fakePass)
	other := newFakeUpstream(t, "account-b", fakePass)
	sup := newSupplier(up.url(), other.url())
	p := startProxy(t, func(c *Config) { c.Supplier = sup })

	addr := target.Listener.Addr().String()
	c, resp, br := connectVia(t, p.Addr(), addr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: "+addr+"\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	inner, err := http.ReadResponse(bufio.NewReader(br), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer inner.Body.Close()
	if inner.StatusCode != http.StatusPaymentRequired || other.requests() != 0 {
		t.Fatalf("status = %d, other account asked %d times", inner.StatusCode, other.requests())
	}
	if marks := sup.Marks(); len(marks) != 1 || !marks[0].ok {
		t.Fatalf("marks = %v, want the one successful tunnel", marks)
	}
}

func TestPlainProxy402(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		wantStatus int
		wantMoved  bool
	}{
		{"GET moves to another account", http.MethodGet, http.StatusOK, true},
		{"HEAD moves to another account", http.MethodHead, http.StatusOK, true},
		{"POST is not repeated", http.MethodPost, http.StatusPaymentRequired, false},
		{"DELETE is not repeated", http.MethodDelete, http.StatusPaymentRequired, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spent := spentUpstream(t, "account-a")
			good := newFakeUpstream(t, "account-b", fakePass)
			sup := newSupplier(spent.url(), good.url())
			p := startProxy(t, func(c *Config) { c.Supplier = sup })

			var body io.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader("payload")
			}
			req, err := http.NewRequest(tc.method, "http://target.example/page", body)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := proxyClient(t, p.Proxy).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			waitMetric(t, p.reg, "egressproxy_upstream_attempts_total", map[string]string{"result": "payment_required"}, 1)
			if tc.wantMoved {
				waitMetric(t, p.reg, "egressproxy_requests_total", reqLabels("http", "ok"), 1)
				if marks := sup.Marks(); len(marks) != 1 || marks[0] != (mark{good.addr(), true}) {
					t.Fatalf("marks = %v", marks)
				}
				return
			}
			waitMetric(t, p.reg, "egressproxy_requests_total", reqLabels("http", "upstream_error"), 1)
			if good.requests() != 0 {
				t.Fatal("the request was sent again")
			}
			if marks := sup.Marks(); len(marks) != 0 {
				t.Fatalf("marks = %v: a proxy's 402 is not a success", marks)
			}
		})
	}
}

func TestPlainProxy402WithOneUpstreamIsRelayedAndNotASuccess(t *testing.T) {
	spent := spentUpstream(t, "account-a")
	sup := newSupplier(spent.url())
	p := startProxy(t, func(c *Config) { c.Supplier = sup })

	resp, err := proxyClient(t, p.Proxy).Get("http://target.example/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPaymentRequired || string(body) != "answered 402" || resp.Header.Get("X-Webshare-Error-Reason") != spentReason {
		t.Fatalf("got %d %q, want the proxy's own answer relayed", resp.StatusCode, body)
	}
	if spent.requests() != 1 || len(sup.Marks()) != 0 {
		t.Fatalf("requests = %d, marks = %v", spent.requests(), sup.Marks())
	}
	waitMetric(t, p.reg, "egressproxy_requests_total", reqLabels("http", "upstream_error"), 1)
}

func TestPlainTarget402IsAnOrdinaryAnswer(t *testing.T) {
	up := newFakeUpstream(t, "account-a", fakePass)
	up.setPlainAnswer(http.StatusPaymentRequired, "") // the target's: no Webshare header
	other := newFakeUpstream(t, "account-b", fakePass)
	sup := newSupplier(up.url(), other.url())
	p := startProxy(t, func(c *Config) { c.Supplier = sup })

	resp, err := proxyClient(t, p.Proxy).Get("http://target.example/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired || other.requests() != 0 {
		t.Fatalf("status = %d, other account asked %d times", resp.StatusCode, other.requests())
	}
	if marks := sup.Marks(); len(marks) != 1 || marks[0] != (mark{up.addr(), true}) {
		t.Fatalf("marks = %v, want the exit counted as working", marks)
	}
	waitMetric(t, p.reg, "egressproxy_requests_total", reqLabels("http", "ok"), 1)
	waitMetric(t, p.reg, "egressproxy_upstream_attempts_total", map[string]string{"result": "payment_required"}, 0)
}

func TestProxy402OnAPinnedRouteIsNotReportedAsASuccess(t *testing.T) {
	spent := spentUpstream(t, "route-user")
	proxyURLFile := filepath.Join(t.TempDir(), "route.proxy")
	if err := os.WriteFile(proxyURLFile, []byte(spent.url()), 0o600); err != nil {
		t.Fatal(err)
	}
	router, err := proxysupplier.NewRouteRouter(proxysupplier.RouteRouterConfig{Providers: []proxysupplier.RouteProviderConfig{{
		ID: "static", Type: proxysupplier.RouteProviderStatic, Pools: []proxysupplier.StaticRoutePoolConfig{{
			ID: "trial", AccountID: "trial-account", Class: proxysupplier.PoolClassDC, ProxyURLFile: proxyURLFile,
		}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Close)
	candidates, err := router.ResolveCandidates(proxysupplier.RouteIntent{PoolID: "trial"})
	if err != nil {
		t.Fatal(err)
	}
	selection, err := router.SelectRoute(candidates[0], false)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := make(chan proxysupplier.RouteOutcome, 4)
	p := startProxy(t, func(c *Config) {
		c.Supplier = nil
		c.RouteSelection = &selection
		c.OnRouteOutcome = func(o proxysupplier.RouteOutcome) { outcomes <- o }
	})
	resp, err := proxyClient(t, p.Proxy).Get("http://target.example/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired || spent.requests() != 1 {
		t.Fatalf("status = %d after %d requests, want the route's 402 once", resp.StatusCode, spent.requests())
	}
	waitMetric(t, p.reg, "egressproxy_requests_total", reqLabels("http", "upstream_error"), 1)
	if len(outcomes) != 0 {
		t.Fatalf("route outcomes = %d, want none", len(outcomes))
	}
}
