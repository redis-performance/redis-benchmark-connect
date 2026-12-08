package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNamedGroupDial(t *testing.T) {
	for _, group := range []tls.CurveID{tls.X25519, tls.X25519MLKEM768} {
		srv := httptest.NewUnstartedServer(nil)
		srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{group}}
		srv.StartTLS()
		roots := x509.NewCertPool()
		roots.AddCert(srv.Certificate())
		cfg := &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{group}}
		start := time.Now()
		a := dial(srv.Listener.Addr().String(), cfg, "", "", false, false, 2*time.Second)
		if a.err != nil || a.state.CurveID != group {
			t.Fatalf("group %s: %v, got %s", group, a.err, a.state.CurveID)
		}
		cfg = cfg.Clone()
		if group == tls.X25519 {
			cfg.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
		} else {
			cfg.CurvePreferences = []tls.CurveID{tls.X25519}
		}
		bad := dial(srv.Listener.Addr().String(), cfg, "", "", false, false, 2*time.Second)
		if bad.err == nil || bad.stage != "tls" {
			t.Fatal("mismatch did not fail during TLS")
		}
		r := newReport()
		r.add(a, start)
		r.add(bad, start)
		if r.full != 1 || r.failed != 1 || r.success != 1 || r.ring[int64(a.tlsEnd.Sub(start)/time.Second)%60].latency.h.TotalCount() != 1 {
			t.Fatal("incorrect handshake accounting")
		}
		ps, _ := parsePercentiles("99.9")
		output := r.output(ps, time.Since(start), true)
		if output["successful_connections"] != 1 || output["failures_by_phase"].(map[string]int)["tls"] != 1 {
			t.Fatal(output)
		}
		srv.Close()
	}
}
func TestTails(t *testing.T) {
	ps, err := parsePercentiles("0,50,99,99.9,99.99,100")
	if err != nil {
		t.Fatal(err)
	}
	var h samples
	for i := 1; i <= 1000; i++ {
		h.add(time.Duration(i) * time.Microsecond)
	}
	row := h.summary(ps)
	vals := row["percentiles_us"].(map[string]any)
	if vals["p99.9"] == nil || vals["p99.99"] != nil || row["max_us"] != int64(1000) {
		t.Fatal(row)
	}
}

// A successful TLS negotiation remains observable when the subsequent Redis
// command fails. A TCP refusal, however, has no TLS outcome.
func TestSeparateConnectionPhases(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	cfg := &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}
	address := srv.Listener.Addr().String()
	start := time.Now()
	a := dial(address, cfg, "", "invalid", false, false, 500*time.Millisecond)
	srv.Close()
	if a.stage != "AUTH" || a.err == nil || !a.state.HandshakeComplete {
		t.Fatalf("expected a Redis AUTH error after TLS: %v %v", a.stage, a.err)
	}
	b := dial(address, cfg, "", "", false, false, 500*time.Millisecond)
	r := newReport()
	r.add(a, start)
	r.add(b, start)
	if r.success != 0 || r.full != 1 || r.failed != 0 || r.failures["tcp"] != 1 || r.failures["AUTH"] != 1 {
		t.Fatal("incorrect phase classification")
	}
}
func TestIndependentSessionLatencies(t *testing.T) {
	r := newReport()
	ps, _ := parsePercentiles("50,100")
	epoch := time.Now()
	for _, tc := range []struct {
		resumed bool
		d       time.Duration
	}{{false, time.Millisecond}, {true, time.Microsecond}, {true, 3 * time.Microsecond}} {
		r.add(attempt{tlsEnd: epoch, handshake: tc.d, state: tls.ConnectionState{HandshakeComplete: true, DidResume: tc.resumed}}, epoch)
	}
	for _, p := range []*populations{&r.classes, &r.ring[0].classes} {
		f, s := p.full.summary(ps), p.resumed.summary(ps)
		if f["max_us"] != int64(1000) || s["max_us"] != int64(3) || f["percentiles_us"].(map[string]any)["p50"] != nil || s["percentiles_us"].(map[string]any)["p50"] == nil {
			t.Fatalf("incorrect independent distributions: %v, %v", f, s)
		}
	}
}
