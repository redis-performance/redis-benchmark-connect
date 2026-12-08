package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var version = "1.0.3"

func main() {
	var targetIP, port, password, tlsVersion, certFile, certKey, caCertFile string
	var useTLS, tlsInsecureSkipVerify, showHelp, showVersion, setCommand, parallel, hello, outputFile bool
	var numConnections int

	flag.StringVar(&targetIP, "ip", "localhost", "Redis server IP address")
	flag.StringVar(&port, "port", "6379", "Redis server port")
	flag.StringVar(&password, "password", "", "Redis server password")
	flag.StringVar(&tlsVersion, "tlsVersion", "1.2", "TLS version (1.2 or 1.3)")
	flag.StringVar(&certFile, "certFile", "", "Path to client certificate")
	flag.StringVar(&certKey, "certKey", "", "Path to client private key")
	flag.StringVar(&caCertFile, "caCertFile", "", "Path a file containing CA certificates")
	flag.BoolVar(&useTLS, "tls", false, "Use TLS for connection")
	flag.BoolVar(&tlsInsecureSkipVerify, "tlsSkipVerify", false, "Skip verification of server certificate")
	flag.BoolVar(&setCommand, "setCommand", false, "Send additional SET command for every connection")
	flag.BoolVar(&showHelp, "help", false, "Display usage")
	flag.BoolVar(&parallel, "parallel", false, "Run connections in parallel")
	flag.BoolVar(&showVersion, "version", false, "Display version")
	flag.BoolVar(&hello, "hello", false, "Send Hello command after connection")
	flag.BoolVar(&outputFile, "outputFile", false, "Append per-connection timings in milliseconds to output.txt")
	flag.IntVar(&numConnections, "numConnections", 100, "Number of connections to establish")

	resume := flag.Bool("tls-resume", false, "Share session tickets across connections and send PING to receive tickets")
	serverLibrary := flag.String("server-tls-library", "", "Server TLS library/provider version from operator inventory (optional)")
	groups := flag.String("tls-groups", "", "Colon-separated TLS 1.3 named groups (one name for a strict offer)")
	suite := flag.String("tls-expected-suite", "", "Require the negotiated TLS 1.3 cipher suite to match")
	parallelism := flag.Int("parallelism", 32, "Maximum simultaneous dials with -parallel")
	timeout := flag.Duration("timeout", 30*time.Second, "Timeout for connection setup and Redis I/O")
	tails := flag.String("print-percentiles", "50,99,99.9", "Comma-separated latency percentiles")
	jsonPath := flag.String("json-out-file", "", "Write structured results to this path")
	flag.Parse()

	if showHelp {
		flag.Usage()
		return
	}

	if showVersion {
		fmt.Printf("Version: %s\n", version)
		return
	}

	if numConnections <= 0 || *parallelism <= 0 || *timeout <= 0 {
		fatal(fmt.Errorf("numConnections, parallelism and timeout must be positive"))
	}
	percentiles, err := parsePercentiles(*tails)
	if err != nil {
		fatal(err)
	}
	var config *tls.Config
	if useTLS {
		config, err = createTLSConfig(tlsVersion, certFile, certKey, caCertFile, tlsInsecureSkipVerify)
		if err != nil {
			fatal(err)
		}
		config.ServerName = targetIP
		if *resume {
			config.ClientSessionCache = tls.NewLRUClientSessionCache(1)
		}
		if *groups != "" {
			if tlsVersion != "1.3" {
				fatal(fmt.Errorf("--tls-groups requires --tlsVersion 1.3"))
			}
			for _, name := range strings.Split(*groups, ":") {
				group, ok := map[string]tls.CurveID{"X25519": tls.X25519, "X25519MLKEM768": tls.X25519MLKEM768,
					"P-256": tls.CurveP256, "P-384": tls.CurveP384, "P-521": tls.CurveP521}[name]
				if !ok {
					fatal(fmt.Errorf("unsupported TLS group %q", name))
				}
				config.CurvePreferences = append(config.CurvePreferences, group)
			}
		}
		if *suite != "" {
			allowed := false
			for _, s := range tls.CipherSuites() {
				if s.Name == *suite && len(s.SupportedVersions) == 1 && s.SupportedVersions[0] == tls.VersionTLS13 {
					allowed = true
				}
			}
			if tlsVersion != "1.3" || !allowed {
				fatal(fmt.Errorf("expected a TLS 1.3 suite with --tlsVersion 1.3"))
			}
		}
	} else if *groups != "" || *suite != "" || *resume {
		fatal(fmt.Errorf("TLS settings require --tls"))
	}
	workers := 1
	if parallel {
		workers = min(numConnections, *parallelism)
	}
	var file *os.File
	if outputFile {
		file, err = os.OpenFile("output.txt", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			fatal(err)
		}
	}
	started := time.Now()
	var next atomic.Int64
	var wg sync.WaitGroup
	results := make(chan attempt, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= int64(numConnections) {
				results <- dial(net.JoinHostPort(targetIP, port), config, *suite, password, hello, setCommand, *timeout)
			}
		}()
	}
	go func() { wg.Wait(); close(results) }()
	report := newReport()
	var total time.Duration
	var firstError error
	for a := range results {
		report.add(a, started)
		if a.err != nil {
			if firstError == nil {
				firstError = fmt.Errorf("%s: %w", a.stage, a.err)
			}
			continue
		}
		total += a.connected
		if file != nil {
			if _, err = fmt.Fprintf(file, "%.3f\n", float64(a.connected)/float64(time.Millisecond)); err != nil {
				fatal(err)
			}
		}
	}
	if file != nil {
		if err = file.Close(); err != nil {
			fatal(err)
		}
	}
	elapsed := time.Since(started)
	kind := "unencrypted"
	if config != nil {
		kind = "TLS"
	}
	fmt.Printf("Established %d %s connections in %v\n", report.success, kind, elapsed)
	if report.success > 0 {
		fmt.Printf("Average connection time: %.3fms\n", float64(total)/float64(time.Millisecond)/float64(report.success))
	}
	output := report.output(percentiles, elapsed, config != nil)
	output["tool_version"] = version
	output["go_version"] = runtime.Version()
	output["architecture"] = runtime.GOARCH
	output["connections_requested"] = numConnections
	output["workers"] = workers
	output["hello"] = hello
	output["set_command"] = setCommand
	output["authentication_requested"] = password != ""
	output["timeout_seconds"] = timeout.Seconds()
	if config != nil {
		output["verification_enabled"] = !config.InsecureSkipVerify
		output["client_certificate_configured"] = len(config.Certificates) > 0
		if *serverLibrary != "" {
			output["operator_reported_server_tls_library"] = *serverLibrary
		}
		output["session_cache_enabled"] = *resume
		output["crypto_provider"] = "Go crypto/tls"
		output["requested_tls_groups"] = *groups
		output["requested_tls_version"] = tlsVersion
		output["expected_tls_suite"] = *suite
	}
	if *jsonPath != "" {
		data, err := json.MarshalIndent(output, "", "  ")
		if err != nil {
			fatal(err)
		}
		if err = os.WriteFile(*jsonPath, append(data, '\n'), 0644); err != nil {
			fatal(err)
		}
	}
	if firstError != nil {
		fatal(firstError)
	}
}
func fatal(err error) { fmt.Fprintln(os.Stderr, err); os.Exit(1) }

func createTLSConfig(tlsVersion, certFile, certKey, caCertFile string, tlsInsecureSkipVerify bool) (*tls.Config, error) {
	tlsConfig := &tls.Config{}

	// Load client certificate and private key if provided
	if (certFile == "") != (certKey == "") {
		return nil, fmt.Errorf("provide both certFile and certKey")
	}
	if certFile != "" && certKey != "" {
		cert, err := tls.LoadX509KeyPair(certFile, certKey)
		if err != nil {
			return nil, fmt.Errorf("error loading client certificate: %v", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}

	// Load CA certificates if provided
	if caCertFile != "" {
		caCert, err := os.ReadFile(caCertFile)
		if err != nil {
			return nil, fmt.Errorf("error reading CA certificate file: %v", err)
		}
		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("CA file contains no certificates")
		}
		tlsConfig.RootCAs = caCertPool
	}

	if tlsVersion != "" {
		// Set TLS version based on the specified parameter
		switch tlsVersion {
		case "1.2":
			tlsConfig.MinVersion = tls.VersionTLS12
			tlsConfig.MaxVersion = tls.VersionTLS12
		case "1.3":
			tlsConfig.MinVersion = tls.VersionTLS13
			tlsConfig.MaxVersion = tls.VersionTLS13
		default:
			return nil, fmt.Errorf("invalid TLS version specified")
		}
	}

	// InsecureSkipVerify controls whether a client verifies the
	// server's certificate chain and host name.
	// If InsecureSkipVerify is true, TLS accepts any certificate
	// presented by the server and any host name in that certificate.
	// In this mode, TLS is susceptible to man-in-the-middle attacks.
	// This should be used only for testing.
	tlsConfig.InsecureSkipVerify = tlsInsecureSkipVerify

	return tlsConfig, nil
}
