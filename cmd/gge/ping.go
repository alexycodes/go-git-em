package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

const pingTimeout = 10 * time.Second

// pingDialer ends a dial that goes on after its ping gave up.
var pingDialer = &net.Dialer{Timeout: pingTimeout}

// pingTransport opens a connection for each ping, and closes one that opens
// only after its ping gave up: a kept one that died unnoticed would fail the
// next pings too. With a dialer of its own, it speaks HTTP/1 only, since HTTP/2
// would keep such a connection.
var pingTransport http.RoundTripper = &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	DialContext:         pingDialer.DialContext,
	TLSHandshakeTimeout: pingTimeout, // a handshake goes on after its ping gave up too
	DisableKeepAlives:   true,
}

// ping calls a repository's ping URL, so that a monitoring service can alert
// when the calls stop. Its errors leave out the URL, which is a secret.
func ping(ctx context.Context, rawURL string) error {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, nil)
	if err != nil {
		return errors.New("invalid URL") // err quotes it
	}
	if user := req.URL.User; user != nil {
		password, _ := user.Password()
		req.SetBasicAuth(user.Username(), password)
	}
	// An http.Client would follow redirects, which can give the URL away: to
	// another server, as the Referer, and in errors.
	resp, err := pingTransport.RoundTrip(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close() // only the status counts
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the server answered with status %d", resp.StatusCode) // resp.Status can repeat the URL
	}
	return nil
}
