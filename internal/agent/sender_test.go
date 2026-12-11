package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/Doublefire-Chen/Telltale/internal/protocol/v1"
)

const testToken = "tt_test-token"

// fakeCollector returns fixed metrics and a Host Info whose hostname tests can change.
type fakeCollector struct {
	mu       sync.Mutex
	hostname string
}

func (*fakeCollector) Sample(context.Context) v1.Report {
	cpu, mem := 12.5, uint64(512<<20)
	return v1.Report{CPUPercent: &cpu, MemoryUsed: &mem}
}

func (c *fakeCollector) HostInfo(context.Context) v1.HostInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	name := c.hostname
	if name == "" {
		name = "fake-host"
	}
	return v1.HostInfo{Hostname: name, OS: "linux"}
}

func (c *fakeCollector) setHostname(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hostname = name
}

// received is one request as seen by the fake Dashboard.
type received struct {
	method, path, rawQuery string
	proto                  int
	header                 http.Header
	report                 v1.Report
	hostInfo               v1.HostInfo
}

// fakeDashboard records requests and answers each with respond.
type fakeDashboard struct {
	mu       sync.Mutex
	requests []received
	respond  func(w http.ResponseWriter, r *http.Request)
}

func (d *fakeDashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	got := received{method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery, proto: r.ProtoMajor, header: r.Header.Clone()}
	if r.URL.Path == v1.HostInfoPath {
		json.Unmarshal(body, &got.hostInfo)
	} else {
		json.Unmarshal(body, &got.report)
	}
	d.mu.Lock()
	d.requests = append(d.requests, got)
	respond := d.respond
	d.mu.Unlock()
	if respond != nil {
		respond(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *fakeDashboard) snapshot() []received {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]received(nil), d.requests...)
}

// onPath returns the requests to one endpoint.
func onPath(reqs []received, path string) []received {
	var out []received
	for _, r := range reqs {
		if r.path == path {
			out = append(out, r)
		}
	}
	return out
}

// runUntil runs the sender until done reports true for the requests so far (or a timeout).
func runUntil(t *testing.T, s *Sender, d *fakeDashboard, done func([]received) bool) []received {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { s.Run(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if reqs := d.snapshot(); done(reqs) {
			return reqs
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met after %d requests", len(d.snapshot()))
	return nil
}

// runFor runs the sender until it has sent n Reports.
func runFor(t *testing.T, s *Sender, d *fakeDashboard, n int) []received {
	t.Helper()
	return runUntil(t, s, d, func(reqs []received) bool { return len(onPath(reqs, v1.ReportPath)) >= n })
}

func TestSendsReportsOverHTTP2WithBearerToken(t *testing.T) {
	d := &fakeDashboard{}
	srv := httptest.NewUnstartedServer(d)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	s := newSender(srv.URL+"/", testToken, 20*time.Millisecond, "v1.2.3", &fakeCollector{}, nil, srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs)
	s.build = "fingerprint"
	reqs := runUntil(t, s, d, func(reqs []received) bool {
		return len(onPath(reqs, v1.ReportPath)) >= 3 && len(onPath(reqs, v1.HostInfoPath)) > 0
	})

	if info := onPath(reqs, v1.HostInfoPath)[0].hostInfo; info.Hostname != "fake-host" || info.AgentVersion != "v1.2.3" || info.AgentBuild != "fingerprint" {
		t.Fatalf("Host Info %+v, want Host Info with the Agent version and fingerprint", info)
	}
	for _, r := range reqs {
		if r.method != http.MethodPost || (r.path != v1.ReportPath && r.path != v1.HostInfoPath) {
			t.Fatalf("request %s %s", r.method, r.path)
		}
		if r.proto != 2 {
			t.Fatalf("request used HTTP/%d, want HTTP/2", r.proto)
		}
		if got := r.header.Get("Authorization"); got != "Bearer "+testToken {
			t.Fatalf("Authorization = %q", got)
		}
		if strings.Contains(r.rawQuery, testToken) || strings.Contains(r.path, testToken) {
			t.Fatal("Host token appears in the URL")
		}
		if r.path != v1.ReportPath {
			continue
		}
		if r.report.IntervalMS != 20 || r.report.Time == 0 {
			t.Fatalf("report interval_ms=%d time=%d", r.report.IntervalMS, r.report.Time)
		}
		if r.report.CPUPercent == nil || *r.report.CPUPercent != 12.5 || r.report.MemoryUsed == nil {
			t.Fatalf("report metrics not sent: %+v", r.report)
		}
	}
}

// TestIgnoresEverythingButTheStatusCode checks the one-way property (ADR 0001):
// whatever the Dashboard answers, the Agent keeps sending the same Reports to
// the same place, follows no redirects, keeps no cookies and writes no files.
func TestIgnoresEverythingButTheStatusCode(t *testing.T) {
	elsewhere := &fakeDashboard{}
	other := httptest.NewServer(elsewhere)
	defer other.Close()

	responses := []func(w http.ResponseWriter){
		func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"command":"rm -rf /","interval_ms":1,"dashboard_url":"`+other.URL+`","update":"https://evil.example/agent"}`)
		},
		func(w http.ResponseWriter) {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "planted"})
			w.WriteHeader(http.StatusNoContent)
		},
		func(w http.ResponseWriter) {
			w.Header().Set("Location", other.URL+v1.ReportPath)
			w.WriteHeader(http.StatusTemporaryRedirect)
		},
		func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, strings.Repeat("x", 1<<20))
		},
	}
	var i atomic.Int64 // Host Info and Reports arrive concurrently
	d := &fakeDashboard{}
	d.respond = func(w http.ResponseWriter, _ *http.Request) {
		responses[(i.Add(1)-1)%int64(len(responses))](w)
	}
	srv := httptest.NewServer(d)
	defer srv.Close()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "agent.toml")
	config := "dashboard_url = \"" + srv.URL + "\"\ntoken = \"" + testToken + "\"\ninterval = \"1s\"\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cwd, _ := os.Getwd()
	before := listDir(t, dir)
	beforeCwd := listDir(t, cwd)

	s := NewSender(cfg, &fakeCollector{}, "v1.2.3", nil)
	s.interval = 20 * time.Millisecond
	s.hostInfoCheck = 0 // re-read Host Info every tick, so it is sent under every kind of response
	reqs := runFor(t, s, d, 2*len(responses)+1)

	for _, r := range reqs {
		if r.path == v1.HostInfoPath {
			if r.header.Get("Authorization") != "Bearer "+testToken || r.header.Get("Cookie") != "" {
				t.Fatal("Agent changed how it sends Host Info")
			}
			continue
		}
		if r.path != v1.ReportPath || r.header.Get("Authorization") != "Bearer "+testToken {
			t.Fatalf("Agent changed what it sends: %s %q", r.path, r.header.Get("Authorization"))
		}
		if r.header.Get("Cookie") != "" {
			t.Fatal("Agent sent a cookie the Dashboard set")
		}
		if r.report.IntervalMS != 20 {
			t.Fatalf("Agent changed its interval to %d ms", r.report.IntervalMS)
		}
	}
	if n := len(elsewhere.snapshot()); n != 0 {
		t.Fatalf("Agent followed the Dashboard to another server (%d requests)", n)
	}
	if after, _ := os.ReadFile(configPath); string(after) != config {
		t.Fatal("config file changed")
	}
	if after := listDir(t, dir); after != before {
		t.Fatalf("config directory changed: %q -> %q", before, after)
	}
	if after := listDir(t, cwd); after != beforeCwd {
		t.Fatalf("working directory changed: %q -> %q", beforeCwd, after)
	}
}

func TestKeepsSendingWhenRejected(t *testing.T) {
	d := &fakeDashboard{respond: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }}
	srv := httptest.NewServer(d)
	defer srv.Close()
	runFor(t, newSender(srv.URL, testToken, 20*time.Millisecond, "dev", &fakeCollector{}, nil, nil), d, 3)
}

func TestHostInfoSentOnChangeAndRefresh(t *testing.T) {
	d := &fakeDashboard{}
	srv := httptest.NewServer(d)
	defer srv.Close()
	c := &fakeCollector{}
	s := newSender(srv.URL, testToken, 10*time.Millisecond, "dev", c, nil, nil)
	s.hostInfoCheck = 0

	// Unchanged Host Info is not resent on every check.
	reqs := runFor(t, s, d, 10)
	if n := len(onPath(reqs, v1.HostInfoPath)); n != 1 {
		t.Fatalf("unchanged Host Info sent %d times, want once", n)
	}

	// A change is sent on the next check.
	c.setHostname("renamed")
	reqs = runUntil(t, s, d, func(reqs []received) bool {
		infos := onPath(reqs, v1.HostInfoPath)
		return len(infos) >= 2 && infos[len(infos)-1].hostInfo.Hostname == "renamed"
	})
	if n := len(onPath(reqs, v1.HostInfoPath)); n != 2 {
		t.Fatalf("Host Info sent %d times after one change, want 2", n)
	}

	// Once the refresh period passes, it is resent unchanged.
	s.hostInfoRefresh = 0
	runUntil(t, s, d, func(reqs []received) bool { return len(onPath(reqs, v1.HostInfoPath)) >= 4 })
}

func TestHostInfoRetriedUntilAccepted(t *testing.T) {
	var mu sync.Mutex
	failures := 3
	d := &fakeDashboard{}
	d.respond = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == v1.HostInfoPath && failures > 0 {
			failures--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	srv := httptest.NewServer(d)
	defer srv.Close()
	s := newSender(srv.URL, testToken, 10*time.Millisecond, "dev", &fakeCollector{}, nil, nil)

	reqs := runFor(t, s, d, 10)
	// Three refusals, then one accepted send, then nothing more (unchanged).
	if n := len(onPath(reqs, v1.HostInfoPath)); n != 4 {
		t.Fatalf("Host Info sent %d times, want 4 (3 refused + 1 accepted)", n)
	}
}

// TestHostInfoDoesNotHoldBackReports answers no Host Info, as when the
// Dashboard's AAAA record points into an IPv6 blackhole: Reports must keep
// their interval while Host Info waits for its timeout.
func TestHostInfoDoesNotHoldBackReports(t *testing.T) {
	release := make(chan struct{})
	d := &fakeDashboard{}
	d.respond = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == v1.HostInfoPath {
			<-release
		}
		w.WriteHeader(http.StatusNoContent)
	}
	srv := httptest.NewServer(d)
	defer srv.Close()
	defer close(release) // before srv.Close, which waits for the hung requests
	s := newSender(srv.URL, testToken, 10*time.Millisecond, "dev", &fakeCollector{}, nil, nil)

	start := time.Now()
	runFor(t, s, d, 10)
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("10 Reports took %v while Host Info hung", took)
	}
}

func listDir(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		info, _ := e.Info()
		names = append(names, e.Name()+"@"+info.ModTime().String())
	}
	return strings.Join(names, ",")
}

// TestHostInfoSentOverBothIPFamilies serves one fake Dashboard on 127.0.0.1
// and ::1 under the name "localhost" and checks Host Info reaches it over both.
func TestHostInfoSentOverBothIPFamilies(t *testing.T) {
	ln4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln4.Addr().(*net.TCPAddr).Port
	ln6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
	if err != nil {
		ln4.Close()
		t.Skipf("no IPv6 loopback: %v", err)
	}
	if addrs, _ := net.LookupHost("localhost"); !slices.Contains(addrs, "::1") || !slices.Contains(addrs, "127.0.0.1") {
		ln4.Close()
		ln6.Close()
		t.Skipf("localhost does not resolve to both families: %v", addrs)
	}

	var mu sync.Mutex
	from := map[string]bool{}
	d := &fakeDashboard{}
	d.respond = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == v1.HostInfoPath {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			mu.Lock()
			from[host] = true
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}
	srv := &http.Server{Handler: d}
	go srv.Serve(ln4)
	go srv.Serve(ln6)
	defer srv.Close()

	s := newSender(fmt.Sprintf("http://localhost:%d", port), testToken, 10*time.Millisecond, "dev", &fakeCollector{}, nil, nil)
	runUntil(t, s, d, func([]received) bool {
		mu.Lock()
		defer mu.Unlock()
		return from["127.0.0.1"] && from["::1"]
	})
}

// TestResumesWithoutBacklogAfterOutage starts the Agent while nothing listens
// at the Dashboard's address, then brings the Dashboard up: the Agent resumes
// at its normal pace with current Reports, replaying nothing from the outage.
func TestResumesWithoutBacklogAfterOutage(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens here yet

	d := &fakeDashboard{}
	s := newSender("http://"+addr, testToken, 20*time.Millisecond, "dev", &fakeCollector{}, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)

	time.Sleep(200 * time.Millisecond) // about ten intervals of outage
	ln, err = net.Listen("tcp4", addr)
	if err != nil {
		t.Skipf("could not reclaim %s: %v", addr, err)
	}
	up := time.Now()
	srv := &http.Server{Handler: d}
	go srv.Serve(ln)
	defer srv.Close()

	time.Sleep(50 * time.Millisecond) // about two intervals after recovery
	reports := onPath(d.snapshot(), v1.ReportPath)
	if len(reports) == 0 {
		t.Fatal("Agent did not resume reporting")
	}
	if len(reports) > 4 {
		t.Fatalf("%d Reports within 50ms of recovery: the outage was replayed", len(reports))
	}
	if first := time.UnixMilli(reports[0].report.Time); first.Before(up.Add(-25 * time.Millisecond)) {
		t.Fatalf("first Report after recovery was sampled %v before the Dashboard came up", up.Sub(first))
	}
}

func TestLogsRejectionOnceAndKeepsInterval(t *testing.T) {
	d := &fakeDashboard{respond: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }}
	srv := httptest.NewServer(d)
	defer srv.Close()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	start := time.Now()
	reqs := runFor(t, newSender(srv.URL, testToken, 20*time.Millisecond, "dev", &fakeCollector{}, logger, nil), d, 6)
	elapsed := time.Since(start)

	if n := strings.Count(logs.String(), "rejected the Host token"); n != 1 {
		t.Fatalf("logged the rejection %d times, want once:\n%s", n, logs.String())
	}
	// Six Reports take about five intervals: the Agent neither hammers nor backs off.
	if reports := onPath(reqs, v1.ReportPath); elapsed < 5*20*time.Millisecond || elapsed > 1*time.Second {
		t.Fatalf("%d Reports took %v at a 20ms interval", len(reports), elapsed)
	}
}

// silencingProxy forwards TCP connections to target until silence is called.
// From then on the connections it already has go silent, as when the Host's
// address is renumbered: writes into them still succeed, but nothing is
// delivered either way and nothing closes them. Later connections work.
type silencingProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	conns  []*atomic.Bool // one per connection: true once silenced
}

func newSilencingProxy(t *testing.T, target string) *silencingProxy {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &silencingProxy{ln: ln, target: target}
	t.Cleanup(func() { ln.Close() })
	go p.serve(t)
	return p
}

func (p *silencingProxy) serve(t *testing.T) {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		out, err := net.Dial("tcp", p.target)
		if err != nil {
			in.Close()
			continue
		}
		t.Cleanup(func() { in.Close(); out.Close() })
		silent := new(atomic.Bool)
		p.mu.Lock()
		p.conns = append(p.conns, silent)
		p.mu.Unlock()
		go forwardUnlessSilent(out, in, silent)
		go forwardUnlessSilent(in, out, silent)
	}
}

// forwardUnlessSilent copies src to dst, dropping what it reads once silent.
func forwardUnlessSilent(dst, src net.Conn, silent *atomic.Bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if err != nil {
			return
		}
		if !silent.Load() {
			dst.Write(buf[:n])
		}
	}
}

// silence makes every connection made so far go silent.
func (p *silencingProxy) silence() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Store(true)
	}
}

// TestRecoversFromSilentlyDeadConnection reports over HTTP/2 through a proxy,
// then lets the connection die without being closed: the Agent must notice,
// and resume reporting on a new connection well before the kernel would give up.
func TestRecoversFromSilentlyDeadConnection(t *testing.T) {
	var mu sync.Mutex
	var silenced bool
	oldConns := map[string]bool{} // proxy-side addresses of connections that went silent
	resumed := make(chan struct{})
	d := &fakeDashboard{}
	d.respond = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == v1.ReportPath {
			mu.Lock()
			if !silenced {
				oldConns[r.RemoteAddr] = true
			} else if !oldConns[r.RemoteAddr] {
				select {
				case <-resumed:
				default:
					close(resumed)
				}
			}
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}
	srv := httptest.NewUnstartedServer(d)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	proxy := newSilencingProxy(t, srv.Listener.Addr().String())
	rootCAs := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs

	s := newSender("https://"+proxy.ln.Addr().String(), testToken, 20*time.Millisecond, "dev", &fakeCollector{}, nil, rootCAs)
	short := timeouts{request: 100 * time.Millisecond, pingAfter: 100 * time.Millisecond, ping: 100 * time.Millisecond}
	s.client = newClient(rootCAs, "tcp", short)
	for _, ch := range s.infoChannels {
		ch.client = newClient(rootCAs, ch.family, short)
	}

	var silencedAt time.Time
	runUntil(t, s, d, func(reqs []received) bool {
		if silencedAt.IsZero() {
			if len(onPath(reqs, v1.ReportPath)) >= 3 {
				// Silence the proxy first: a Report arriving after this
				// on a connection we already knew is one that was in flight.
				proxy.silence()
				mu.Lock()
				silenced = true
				mu.Unlock()
				silencedAt = time.Now()
			}
			return false
		}
		select {
		case <-resumed:
			return true
		default:
			return false
		}
	})
	t.Logf("resumed %v after the connection went silent", time.Since(silencedAt).Round(time.Millisecond))
}
