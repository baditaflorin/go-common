package proxysupplier

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// spentProxy is a fake upstream proxy: it tunnels CONNECT and answers plain requests, or, while
// spent, refuses both with 402 as Webshare does when a plan is out of bandwidth.
type spentProxy struct {
	srv *httptest.Server

	mu     sync.Mutex
	spent  bool
	hits   int
	bodies []string
}

func newSpentProxy(t *testing.T, spent bool) *spentProxy {
	t.Helper()
	p := &spentProxy{spent: spent}
	p.srv = httptest.NewServer(p)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *spentProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	p.hits++
	p.bodies = append(p.bodies, string(body))
	spent := p.spent
	p.mu.Unlock()
	switch {
	case spent:
		w.Header().Set(WebshareErrorReasonHeader, "client_connect_out_of_bandwidth")
		w.WriteHeader(http.StatusPaymentRequired)
	case r.Method == http.MethodConnect:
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
	default:
		fmt.Fprintf(w, "proxied %s", r.URL.Host)
	}
}

func (p *spentProxy) requests() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hits
}

// proxyMulti builds a supplier with one DC pool per proxy, ranked in the given order.
func proxyMulti(t *testing.T, proxies ...*spentProxy) *webshareMultiSupplier {
	t.Helper()
	pools := make([]*webshareNamedPool, len(proxies))
	var priority []string
	for i, proxy := range proxies {
		id := fmt.Sprintf("pool-%d", i)
		addr := proxy.srv.Listener.Addr().String()
		core := directSupplierForTest("key-"+id, "1")
		installEntries(core, &webshareDirectEntry{addr: addr, proxyURL: "http://" + id + ":pass@" + addr})
		pools[i] = &webshareNamedPool{WebsharePoolConfig: WebsharePoolConfig{ID: id, AccountID: id, Class: PoolClassDC}, supplier: core}
		priority = append(priority, fmt.Sprintf("%s=%d", id, i))
	}
	m := testMulti(pools...)
	m.setPoolPolicy(strings.Join(priority, ","), "")
	return m
}

// trusting makes client accept the TLS test server's certificate.
func trusting(t *testing.T, client *http.Client, server *httptest.Server) *http.Client {
	t.Helper()
	observed, ok := client.Transport.(*graphObservedTransport)
	if !ok {
		t.Fatalf("transport = %T", client.Transport)
	}
	pool := server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	observed.TLSClientConfig = &tls.Config{RootCAs: pool, ServerName: "example.com"}
	return client
}

func echoTarget(t *testing.T, status int) *httptest.Server {
	t.Helper()
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set(WebshareErrorReasonHeader, "forged-by-the-target")
		w.WriteHeader(status)
		fmt.Fprintf(w, "target got %s %q", r.Method, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestHTTPClientMovesToTheNextPoolOnConnect402(t *testing.T) {
	for _, client := range []string{"HTTPClient", "HTTPClientFailClosed"} {
		t.Run(client, func(t *testing.T) {
			spent, good := newSpentProxy(t, true), newSpentProxy(t, false)
			target := echoTarget(t, http.StatusOK)
			m := proxyMulti(t, spent, good)
			build := HTTPClient
			if client == "HTTPClientFailClosed" {
				build = HTTPClientFailClosed
			}
			c := trusting(t, build(m, 5*time.Second), target)

			req, err := http.NewRequest(http.MethodGet, target.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Request.Context().Value(webshareAttemptKey{}) != nil {
				t.Error("the attempt's context came back on resp.Request")
			}
			if got := bodyOf(t, resp); got != `target got GET ""` {
				t.Fatalf("body = %q", got)
			}
			if !stateOf(m, "pool-0").Spent || stateOf(m, "pool-1").Spent {
				t.Fatal("wrong pool marked spent")
			}
			// The next request does not ask the spent pool at all.
			resp, err = c.Get(target.URL)
			if err != nil {
				t.Fatal(err)
			}
			bodyOf(t, resp)
			if spent.requests() != 1 || good.requests() != 2 {
				t.Fatalf("requests = %d spent, %d good", spent.requests(), good.requests())
			}
		})
	}
}

func TestHTTPClientResendsABodyOnlyWhenItCanProduceItAgain(t *testing.T) {
	target := echoTarget(t, http.StatusOK)

	spent, good := newSpentProxy(t, true), newSpentProxy(t, false)
	c := trusting(t, HTTPClient(proxyMulti(t, spent, good), 5*time.Second), target)
	// http.NewRequest gives a bytes.Reader body a GetBody. Nothing of it left before the refusal.
	resp, err := c.Post(target.URL, "text/plain", bytes.NewReader([]byte("payload")))
	if err != nil {
		t.Fatal(err)
	}
	if got := bodyOf(t, resp); got != `target got POST "payload"` {
		t.Fatalf("body = %q", got)
	}

	spent, good = newSpentProxy(t, true), newSpentProxy(t, false)
	m := proxyMulti(t, spent, good)
	c = trusting(t, HTTPClient(m, 5*time.Second), target)
	req, err := http.NewRequest(http.MethodPost, target.URL, io.NopCloser(strings.NewReader("payload")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(req); err == nil || !strings.Contains(err.Error(), "Payment Required") {
		t.Fatalf("err = %v, want the proxy's refusal", err)
	}
	if good.requests() != 0 || !stateOf(m, "pool-0").Spent {
		t.Fatal("want the pool marked and the one-shot body not resent")
	}
}

func TestHTTPClientWithEveryPoolSpentTriesEachOnce(t *testing.T) {
	a, b := newSpentProxy(t, true), newSpentProxy(t, true)
	target := echoTarget(t, http.StatusOK)
	c := trusting(t, HTTPClient(proxyMulti(t, a, b), 5*time.Second), target)
	for round := 1; round <= 2; round++ {
		if _, err := c.Get(target.URL); err == nil || !strings.Contains(err.Error(), "Payment Required") {
			t.Fatalf("err = %v", err)
		}
		if a.requests() != round || b.requests() != round {
			t.Fatalf("round %d: requests = %d and %d", round, a.requests(), b.requests())
		}
	}
}

func TestHTTPClientTargets402ThroughATunnelIsNotTheProxys(t *testing.T) {
	first, second := newSpentProxy(t, false), newSpentProxy(t, false)
	target := echoTarget(t, http.StatusPaymentRequired)
	m := proxyMulti(t, first, second)
	resp, err := trusting(t, HTTPClient(m, 5*time.Second), target).Get(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	bodyOf(t, resp)
	if resp.StatusCode != http.StatusPaymentRequired || stateOf(m, "pool-0").Spent || second.requests() != 0 {
		t.Fatalf("status %d, spent %v, second pool asked %d times", resp.StatusCode, stateOf(m, "pool-0").Spent, second.requests())
	}
}

func TestHTTPClientPlainProxy402(t *testing.T) {
	const url = "http://target.example/page"
	spent, good := newSpentProxy(t, true), newSpentProxy(t, false)
	m := proxyMulti(t, spent, good)
	resp, err := HTTPClient(m, 5*time.Second).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	if got := bodyOf(t, resp); resp.StatusCode != http.StatusOK || got != "proxied target.example" {
		t.Fatalf("%d %q", resp.StatusCode, got)
	}
	if !stateOf(m, "pool-0").Spent {
		t.Fatal("pool not marked")
	}

	// A request that reached the proxy is repeated only when that is safe.
	spent, good = newSpentProxy(t, true), newSpentProxy(t, false)
	m = proxyMulti(t, spent, good)
	resp, err = HTTPClient(m, 5*time.Second).Post(url, "text/plain", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	bodyOf(t, resp)
	if resp.StatusCode != http.StatusPaymentRequired || good.requests() != 0 || !stateOf(m, "pool-0").Spent {
		t.Fatalf("status %d, second pool asked %d times", resp.StatusCode, good.requests())
	}
}

func TestHTTPClientForSelectionMarksItsPool(t *testing.T) {
	target := echoTarget(t, http.StatusOK)
	for name, url := range map[string]string{"connect": target.URL, "plain": "http://target.example/"} {
		t.Run(name, func(t *testing.T) {
			spent, good := newSpentProxy(t, true), newSpentProxy(t, false)
			m := proxyMulti(t, spent, good)
			c := HTTPClientForSelection(selectionOf(t, m, "pool-0"), 5*time.Second)
			resp, err := c.Get(url)
			if name == "connect" {
				if err == nil || !strings.Contains(err.Error(), "Payment Required") {
					t.Fatalf("err = %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				bodyOf(t, resp)
				if resp.StatusCode != http.StatusPaymentRequired {
					t.Fatalf("status = %d", resp.StatusCode)
				}
			}
			if !stateOf(m, "pool-0").Spent || good.requests() != 0 {
				t.Fatal("want the pool marked and the client kept on its selection")
			}
			if sel, err := m.SelectDefaultPool(); err != nil || sel.PoolID != "pool-1" {
				t.Fatalf("next selection = %v %v", sel, err)
			}
		})
	}
}

func TestHTTPClientWithoutAnEligiblePoolStillFailsClosed(t *testing.T) {
	m := policyMulti("legacy")
	installEntries(m.pools[0].supplier)
	_, err := HTTPClient(m, time.Second).Get("http://target.example/")
	if !errors.Is(err, ErrProxyUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestSentinelProxyCredentialsStayOutOfErrors(t *testing.T) {
	a := newSpentProxy(t, true)
	m := proxyMulti(t, a)
	target := echoTarget(t, http.StatusOK)
	_, err := trusting(t, HTTPClient(m, 5*time.Second), target).Get(target.URL)
	if err == nil || strings.Contains(err.Error(), "pass") || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString([]byte("pool-0:pass"))) {
		t.Fatalf("err = %v", err)
	}
}
