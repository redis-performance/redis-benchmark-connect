package main

import (
	"crypto/tls"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	hdr "github.com/HdrHistogram/hdrhistogram-go"
)

type percentile struct {
	label   string
	value   float64
	minimum *big.Int
}

func parsePercentiles(s string) ([]percentile, error) {
	var result []percentile
	seen := map[float64]bool{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		v, err := strconv.ParseFloat(p, 64)
		r, ok := new(big.Rat).SetString(p)
		if err != nil || !ok || !isDecimal(p) || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 || seen[v] {
			return nil, fmt.Errorf("invalid or duplicate percentile %q", p)
		}
		seen[v] = true
		minimum := big.NewInt(1)
		if v > 0 && v < 100 {
			rate := big.NewRat(100, 1)
			gap := new(big.Rat).Sub(rate, r)
			rate.Quo(rate, gap)
			minimum.Quo(new(big.Int).Add(rate.Num(), new(big.Int).Sub(rate.Denom(), big.NewInt(1))), rate.Denom())
		}
		result = append(result, percentile{"p" + p, v, minimum})
	}
	return result, nil
}
func isDecimal(s string) bool { return len(s) > 0 && strings.Trim(s, "0123456789.") == "" }

type samples struct {
	h        *hdr.Histogram
	max, min int64
}

func (s *samples) add(d time.Duration) {
	us := d.Microseconds()
	// All connection attempts have a finite timeout. Use the full duration range
	// in microseconds so slow successful samples are never silently dropped.
	if s.h == nil {
		s.h = hdr.New(1, math.MaxInt64/1000, 3)
		s.min = us
	}
	if err := s.h.RecordValue(us); err != nil {
		panic(err)
	}
	s.max = max(s.max, us)
	s.min = min(s.min, us)
}
func (s samples) summary(ps []percentile) map[string]any {
	var n int64
	if s.h != nil {
		n = s.h.TotalCount()
	}
	vals := map[string]any{}
	row := map[string]any{"observations": n, "max_us": nil, "percentiles_us": vals}
	if n > 0 {
		row["max_us"] = s.max
	}
	for _, p := range ps {
		vals[p.label] = nil
		if big.NewInt(n).Cmp(p.minimum) < 0 {
			continue
		}
		switch p.value {
		case 0:
			vals[p.label] = s.min
		case 100:
			vals[p.label] = s.max
		default:
			vals[p.label] = s.h.ValueAtQuantile(p.value)
		}
	}
	return row
}

type populations struct{ full, resumed samples }

func (p *populations) record(resumed bool, d time.Duration) {
	if resumed {
		p.resumed.add(d)
	} else {
		p.full.add(d)
	}
}
func (p *populations) summaries(ps []percentile) map[string]any {
	return map[string]any{"full": p.full.summary(ps), "resumed": p.resumed.summary(ps)}
}

type interval struct {
	classes               populations
	second                int64
	full, resumed, failed int
	latency               samples
}
type report struct {
	classes                        populations
	serverVersion                  string
	full, resumed, failed, success int
	first                          map[string]string
	latency                        samples
	phases                         map[string]*samples
	failures                       map[string]int
	latest                         int64
	ring                           [60]*interval
}

func newReport() *report { return &report{phases: map[string]*samples{}, failures: map[string]int{}} }
func (r *report) phase(name string, d time.Duration) {
	if r.phases[name] == nil {
		r.phases[name] = &samples{}
	}
	r.phases[name].add(d)
}
func (r *report) add(a attempt, start time.Time) {
	if r.serverVersion == "" && a.serverVersion != "" {
		r.serverVersion = a.serverVersion
	}
	if a.err != nil {
		r.failures[a.stage]++
	} else {
		r.success++
	}
	if a.tcp > 0 {
		r.phase("tcp", a.tcp)
	}
	for name, t := range a.commands {
		r.phase(name, t)
	}
	if a.tlsEnd.IsZero() {
		return
	}
	sec := int64(a.tlsEnd.Sub(start) / time.Second)
	r.latest = max(r.latest, sec)
	var bucket *interval
	if sec > r.latest-60 {
		b := &r.ring[sec%60]
		if *b == nil || (*b).second != sec {
			*b = &interval{second: sec}
		}
		bucket = *b
	}
	if !a.state.HandshakeComplete {
		r.failed++
		if bucket != nil {
			bucket.failed++
		}
		return
	}
	if r.first == nil {
		r.first = map[string]string{"protocol": tls.VersionName(a.state.Version), "group": a.state.CurveID.String(), "cipher": tls.CipherSuiteName(a.state.CipherSuite)}
		r.first["certificate_verification"] = "unverified"
		if len(a.state.VerifiedChains) > 0 {
			r.first["certificate_verification"] = "verified"
		}
		if len(a.state.PeerCertificates) > 0 {
			r.first["certificate_public_key_algorithm"] = a.state.PeerCertificates[0].PublicKeyAlgorithm.String()
		}
		if a.state.CurveID == 0 {
			r.first["group"] = "unavailable"
		}
	}
	if a.state.DidResume {
		r.resumed++
		if bucket != nil {
			bucket.resumed++
		}
	} else {
		r.full++
		if bucket != nil {
			bucket.full++
		}
	}
	r.classes.record(a.state.DidResume, a.handshake)
	r.latency.add(a.handshake)
	if bucket != nil {
		bucket.classes.record(a.state.DidResume, a.handshake)
		bucket.latency.add(a.handshake)
	}
}
func printRow(name string, row map[string]any, ps []percentile) {
	fmt.Printf("%s (us): n=%v", name, row["observations"])
	val := func(v any) any {
		if v == nil {
			return "N/A"
		}
		return v
	}
	for _, p := range ps {
		fmt.Printf(" %s=%v", p.label, val(row["percentiles_us"].(map[string]any)[p.label]))
	}
	fmt.Printf(" max=%v\n", val(row["max_us"]))
}
func (r *report) output(ps []percentile, elapsed time.Duration, hasTLS bool) map[string]any {
	phases := map[string]any{}
	for _, name := range []string{"tcp", "AUTH", "HELLO", "SET", "PING"} {
		if hist := r.phases[name]; hist != nil {
			row := hist.summary(ps)
			phases[name] = row
			printRow(name, row, ps)
		}
	}
	out := map[string]any{"successful_connections": r.success, "elapsed_seconds": elapsed.Seconds(), "successful_phase_latencies": phases, "failures_by_phase": r.failures}
	if r.serverVersion != "" {
		out["observed_redis_version"] = r.serverVersion
	} else {
		out["observed_redis_version"] = nil
	}
	for _, stage := range []string{"tcp", "tls", "suite_validation", "AUTH", "HELLO", "SET", "PING"} {
		if n := r.failures[stage]; n > 0 {
			fmt.Printf("Failed %s attempts: %d\n", stage, n)
		}
	}
	if !hasTLS {
		return out
	}
	row := r.latency.summary(ps)
	printRow("TLS handshake latency", row, ps)
	row["by_session_type"] = r.classes.summaries(ps)
	if r.resumed > 0 {
		printRow("Full TLS handshake latency", r.classes.full.summary(ps), ps)
		printRow("Resumed TLS handshake latency", r.classes.resumed.summary(ps), ps)
	}
	row["full"] = r.full
	row["resumed"] = r.resumed
	row["failed"] = r.failed
	row["full_per_second"] = float64(r.full) / elapsed.Seconds()
	row["first_observed_connection"] = r.first
	fmt.Printf("TLS handshakes: %d full, %d resumed, %d failed, %.2f full/s\n", r.full, r.resumed, r.failed, row["full_per_second"])
	if r.first != nil {
		fmt.Printf("Observed TLS connection: %s %s group %s\n", r.first["protocol"], r.first["cipher"], r.first["group"])
	}
	intervals := []map[string]any{}
	kept := 0
	for i := max(int64(0), r.latest-59); i <= r.latest; i++ {
		b := r.ring[i%60]
		if b == nil || b.second != i {
			continue
		}
		s := b.latency.summary(ps)
		s["by_session_type"] = b.classes.summaries(ps)
		s["elapsed_second"] = i
		s["full"] = b.full
		s["resumed"] = b.resumed
		s["failed"] = b.failed
		intervals = append(intervals, s)
		kept += b.full + b.resumed + b.failed
		printRow(fmt.Sprintf("TLS handshake second %d", i), s, ps)
	}
	row["seconds"] = intervals
	row["omitted_outcomes"] = r.full + r.resumed + r.failed - kept
	out["tls_handshakes"] = row
	return out
}
