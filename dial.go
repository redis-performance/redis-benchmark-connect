package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"time"

	"github.com/gomodule/redigo/redis"
)

type attempt struct {
	stage                     string
	err                       error
	tcp, handshake, connected time.Duration
	tlsEnd                    time.Time
	state                     tls.ConnectionState
	commands                  map[string]time.Duration
	serverVersion             string
}

func dial(address string, config *tls.Config, suite, password string, hello, set bool, timeout time.Duration) (a attempt) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	a.stage = "tcp"
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", address)
	if err != nil {
		a.err = err
		return
	}
	defer conn.Close()
	a.tcp = time.Since(started)
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		a.err = err
		return
	}
	if config != nil {
		a.stage = "tls"
		secure := tls.Client(conn, config)
		begin := time.Now()
		err = secure.HandshakeContext(ctx)
		a.tlsEnd = time.Now()
		a.handshake = a.tlsEnd.Sub(begin)
		if err != nil {
			a.err = err
			return
		}
		a.state = secure.ConnectionState()
		if suite != "" && tls.CipherSuiteName(a.state.CipherSuite) != suite {
			a.stage = "suite_validation"
			a.err = fmt.Errorf("negotiated %s, expected %s", tls.CipherSuiteName(a.state.CipherSuite), suite)
			return
		}
		conn = secure
	}
	client := redis.NewConn(conn, timeout, timeout)
	a.commands = make(map[string]time.Duration)
	command := func(name string, args ...interface{}) bool {
		a.stage = name
		begin := time.Now()
		reply, err := client.Do(name, args...)
		a.err = err
		if a.err != nil {
			return false
		}
		a.commands[name] = time.Since(begin)
		if name == "HELLO" {
			// HELLO 2 returns alternating keys and values, including non-strings.
			fields, _ := redis.Values(reply, nil)
			for i := 0; i+1 < len(fields); i += 2 {
				key, _ := redis.String(fields[i], nil)
				if key == "version" {
					a.serverVersion, _ = redis.String(fields[i+1], nil)
					break
				}
			}
		}
		return true
	}
	if password != "" && !command("AUTH", password) {
		return
	}
	a.connected = time.Since(started)
	if config != nil && config.ClientSessionCache != nil && !command("PING") {
		return
	}
	if hello && !command("HELLO", 2) {
		return
	}
	if set && !command("SET", "redis-benchmark-connect", "1") {
		return
	}
	return
}
