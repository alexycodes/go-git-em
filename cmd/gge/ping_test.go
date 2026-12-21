package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alexycodes/go-git-em/internal/backup"
	"github.com/alexycodes/go-git-em/internal/config"
)

// roundTripper answers requests without a network, so that tests can use a
// fake clock.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// answerPings makes f answer every ping until the test ends.
func answerPings(t *testing.T, f roundTripper) {
	t.Helper()
	old := pingTransport
	pingTransport = f
	t.Cleanup(func() { pingTransport = old })
}

func pingOK(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

// noAnswer is a server that never answers.
func noAnswer(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestPing(t *testing.T) {
	var got []string
	mux := http.NewServeMux()
	mux.HandleFunc("/status/{code}", func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		got = append(got, fmt.Sprintf("%s %s %s:%s", r.Method, r.URL, user, password))
		var code int
		if _, err := fmt.Sscan(r.PathValue("code"), &code); err != nil {
			t.Error(err)
		}
		if !r.Close {
			t.Errorf("ping %s would keep its connection", r.URL)
		}
		w.Header().Set("Location", "/status/200")
		w.WriteHeader(code)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	tests := []struct {
		user, path string
		want       string // the only request
		wantErr    string // "" for a ping that arrived
	}{
		{"", "/status/200?token=1", "POST /status/200?token=1 :", ""},
		{"", "/status/204", "POST /status/204 :", ""},
		{"me:to%20ken@", "/status/200", "POST /status/200 me:to ken", ""},
		{"me@", "/status/200", "POST /status/200 me:", ""},
		{"", "/status/301", "POST /status/301 :", "the server answered with status 301"},
		{"", "/status/404", "POST /status/404 :", "the server answered with status 404"},
		{"", "/status/500", "POST /status/500 :", "the server answered with status 500"},
	}
	for _, tt := range tests {
		got = nil
		var msg string
		if err := ping(t.Context(), strings.Replace(srv.URL, "://", "://"+tt.user, 1)+tt.path); err != nil {
			msg = err.Error()
		}
		if msg != tt.wantErr {
			t.Errorf("ping %s%s: error %q, want %q", tt.user, tt.path, msg, tt.wantErr)
		}
		if want := []string{tt.want}; !slices.Equal(got, want) {
			t.Errorf("ping %s%s: requests = %q, want %q", tt.user, tt.path, got, want)
		}
	}
}

// The errors of net/http and net/url can quote the URL. ping's don't.
func TestPingErrorsHideURL(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close() // so connections to it are refused
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://127.0.0.1:port"+r.URL.Path) // an http.Client quotes it, as it isn't valid
		w.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	for _, url := range []string{gone.URL + "/token", redirect.URL + "/token", "https://me:token/ping.example.com"} {
		if err := ping(t.Context(), url); err == nil || strings.Contains(err.Error(), "token") {
			t.Errorf("ping %q: error %v, want one without the token", url, err)
		}
	}
}

func TestPingTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answerPings(t, noAnswer)
		start := time.Now()
		err := ping(t.Context(), "https://ping.example.com/token")
		if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took != 10*time.Second {
			t.Errorf("ping: %v after %v, want a timeout after 10s", err, took)
		}
	})
}

// fakeNetwork sends pings through a copy of pingTransport that calls dial in
// place of the network.
func fakeNetwork(t *testing.T, dial func(context.Context, string, string) (net.Conn, error)) {
	t.Helper()
	tr, ok := pingTransport.(*http.Transport)
	if !ok {
		t.Fatalf("pingTransport is a %T", pingTransport)
	}
	tr = tr.Clone()
	tr.Proxy = nil
	tr.DialContext = dial
	t.Cleanup(tr.CloseIdleConnections) // which also ends the dials still going on
	answerPings(t, tr.RoundTrip)
}

// A connection that opens only after its ping timed out isn't kept for the next
// ping, which would fail if it had died since.
func TestPingLateConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var dials atomic.Int32
		fakeNetwork(t, func(context.Context, string, string) (net.Conn, error) {
			if dials.Add(1) == 1 {
				time.Sleep(pingTimeout + time.Second)
			}
			client, server := net.Pipe()
			go func() {
				if _, err := http.ReadRequest(bufio.NewReader(server)); err == nil {
					_, _ = io.WriteString(server, "HTTP/1.1 204 No Content\r\n\r\n")
				}
				_ = server.Close()
			}()
			return client, nil
		})
		if err := ping(t.Context(), "http://ping.example.com"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("first ping: %v, want a timeout", err)
		}
		time.Sleep(time.Minute)
		if err := ping(t.Context(), "http://ping.example.com"); err != nil {
			t.Errorf("second ping: %v", err)
		}
		if n := dials.Load(); n != 2 {
			t.Errorf("%d connections opened, want one for each of the 2 pings", n)
		}
	})
}

// A TLS handshake that goes on after its ping timed out ends 10 s after it
// began.
func TestPingHandshakeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		closed := make(chan time.Duration, 1)
		fakeNetwork(t, func(context.Context, string, string) (net.Conn, error) {
			time.Sleep(5 * time.Second)
			client, server := net.Pipe()
			go func() {
				_, _ = io.Copy(io.Discard, server) // never answers, until the client closes
				closed <- time.Since(start)
			}()
			return client, nil
		})
		if err := ping(t.Context(), "https://ping.example.com"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ping: %v, want a timeout", err)
		}
		select {
		case took := <-closed:
			if took != 15*time.Second {
				t.Errorf("connection closed after %v, want 15s: 5s to connect, then 10s", took)
			}
		case <-time.After(time.Hour):
			t.Error("the handshake was still going on an hour later")
		}
	})
}

// A dial that goes on after its ping gave up ends 10 s after it began. The
// dial's deadline is checked, as a real dial can't run on a fake clock.
func TestPingDialTimeout(t *testing.T) {
	deadlines := make(chan time.Time, 1)
	pingDialer.ControlContext = func(ctx context.Context, _, _ string, _ syscall.RawConn) error {
		deadline, _ := ctx.Deadline()
		deadlines <- deadline
		return errors.New("not dialed")
	}
	t.Cleanup(func() { pingDialer.ControlContext = nil })
	ctx, cancel := context.WithTimeout(t.Context(), time.Second) // the ping's deadline doesn't reach the dial
	defer cancel()
	start := time.Now()
	if err := ping(ctx, "http://127.0.0.1:1/"); err == nil {
		t.Error("ping arrived without a connection")
	}
	select {
	case deadline := <-deadlines:
		if deadline.IsZero() {
			t.Error("the dial has no deadline")
		} else if deadline.Before(start.Add(pingTimeout)) || deadline.After(time.Now().Add(pingTimeout)) {
			t.Errorf("dial deadline in %v, want %v", deadline.Sub(start), pingTimeout)
		}
	case <-time.After(time.Minute):
		t.Error("ping didn't dial")
	}
}

func pinged(n int) []config.Repository {
	rs := repos(n)
	for i := range rs {
		rs[i].Ping = fmt.Sprintf("https://ping.example.com/token-%d", i)
	}
	return rs
}

// A run without an error pings its repository's own URL, once, after its log
// line. Any other run doesn't.
func TestRunOncePings(t *testing.T) { synctest.Test(t, testRunOncePings) }

func testRunOncePings(t *testing.T) {
	results := map[string]struct {
		res backup.Result
		err error
	}{
		"/backups/0": {backup.Result{Status: backup.Created, Snapshot: "20261101T230000.000Z.bundle"}, nil},
		"/backups/1": {backup.Result{Status: backup.Unchanged}, nil},
		"/backups/2": {backup.Result{Status: backup.Empty}, nil},
		"/backups/3": {backup.Result{}, errors.New("git fetch: exit status 128")},
		"/backups/4": {backup.Result{Status: backup.Created, Snapshot: "20261101T230001.000Z.bundle"}, errors.New("retention: permission denied")},
		"/backups/5": {backup.Result{}, fmt.Errorf("lock the output: %w", backup.ErrLocked)},
		"/backups/6": {backup.Result{Status: backup.Unchanged}, nil}, // no ping URL
		"/backups/7": {backup.Result{}, context.Canceled},            // the signal
		"/backups/8": {backup.Result{Status: backup.Unchanged}, nil}, // never starts
	}
	rs := pinged(len(results))
	rs[6].Ping = ""
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex // pings run beside the next backups
	var logs bytes.Buffer
	var got []string
	logTo := writerFunc(func(p []byte) (int, error) {
		time.Sleep(time.Millisecond) // so that a ping sent before its line would win
		mu.Lock()
		defer mu.Unlock()
		return logs.Write(p)
	})
	answerPings(t, func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.URL.String())
		if output := strings.Replace(r.URL.Path, "token-", "backups/", 1); !strings.Contains(logs.String(), "output="+output+" ") {
			t.Errorf("pinged %s before the backup's log line", r.URL)
		}
		return pingOK(r)
	})
	code := runOnce(ctx, newLogger(logTo, slog.LevelInfo, "text", nil), rs, 1, func(_ context.Context, repo config.Repository, _ *slog.Logger) (backup.Result, error) {
		if repo.Output == "/backups/7" {
			cancel()
		}
		r := results[repo.Output]
		return r.res, r.err
	})
	if code != exitFail {
		t.Errorf("exit code = %d, want %d", code, exitFail)
	}
	slices.Sort(got)
	want := []string{"https://ping.example.com/token-0", "https://ping.example.com/token-1", "https://ping.example.com/token-2"}
	if !slices.Equal(got, want) {
		t.Errorf("pinged %q, want %q", got, want)
	}
	if strings.Contains(logs.String(), "ping") {
		t.Errorf("successful pings are in the logs:\n%s", logs.String())
	}
}

// A failed ping is only a warning, without what's secret in the URL, and the
// next repositories are still backed up.
func TestRunOncePingFails(t *testing.T) {
	answerPings(t, func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Status: "404 No monitor at " + r.URL.Path, Body: io.NopCloser(strings.NewReader("no such monitor"))}, nil
	})
	var logs bytes.Buffer
	code := runOnce(t.Context(), newLogger(&logs, slog.LevelInfo, "text", nil), pinged(2), 1, func(context.Context, config.Repository, *slog.Logger) (backup.Result, error) {
		return backup.Result{Status: backup.Unchanged}, nil
	})
	if code != exitOK || strings.Contains(logs.String(), "token") {
		t.Errorf("exit code = %d, want %d, and no token in the logs:\n%s", code, exitOK, logs.String())
	}
	for i := range 2 {
		want := fmt.Sprintf(`level=WARN msg="can't ping" output=/backups/%d input=https://example.com/%d.git url=https://ping.example.com/xxxxx err="the server answered with status 404"`, i, i)
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, logs.String())
		}
	}
}

// A monitoring service that doesn't answer holds up no backup, neither the next
// repositories' nor the repository's own next one.
func TestPingsHoldUpNoBackup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answerPings(t, noAnswer)
		ran := newRanAt()
		run := func(_ context.Context, repo config.Repository, _ *slog.Logger) (backup.Result, error) {
			ran.add(repo.Output)
			return backup.Result{Status: backup.Unchanged}, nil
		}
		var logs bytes.Buffer
		code := runOnce(t.Context(), newLogger(&logs, slog.LevelInfo, "text", nil), pinged(3), 1, run)
		// It does wait for the pings, to report them.
		if took := time.Since(ran.start); code != exitOK || took != pingTimeout {
			t.Errorf("exit code %d after %v, want %d after %v", code, took, exitOK, pingTimeout)
		}
		for i := range 3 {
			if got, want := ran.get(fmt.Sprintf("/backups/%d", i)), []time.Duration{0}; !slices.Equal(got, want) {
				t.Errorf("repository %d backed up at %v, want %v", i, got, want)
			}
		}
		if n := strings.Count(logs.String(), `msg="can't ping"`); n != 3 {
			t.Errorf("%d warnings, want 3:\n%s", n, logs.String())
		}
	})
	synctest.Test(t, func(t *testing.T) {
		answerPings(t, noAnswer)
		ran := newRanAt()
		rs := everySecond(1)
		rs[0].Ping = "https://ping.example.com/token"
		var logs bytes.Buffer
		stop := daemon(t, &logs, rs, 1, true, func(_ context.Context, repo config.Repository, _ *slog.Logger) (backup.Result, error) {
			ran.add(repo.Output)
			return backup.Result{Status: backup.Unchanged}, nil
		})
		time.Sleep(2500 * time.Millisecond)
		stop()
		if got, want := ran.get("/backups/0"), []time.Duration{0, time.Second, 2 * time.Second}; !slices.Equal(got, want) {
			t.Errorf("backed up at %v, want %v:\n%s", got, want, logs.String())
		}
	})
}

// The daemon pings after each run, at startup and on the schedule alike.
func TestRunDaemonPings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pings := newRanAt()
		answerPings(t, func(r *http.Request) (*http.Response, error) {
			pings.add(r.URL.Path)
			return pingOK(r)
		})
		rs := everySecond(2)
		rs[0].Ping, rs[1].Ping = "https://ping.example.com/0", "https://ping.example.com/1"
		var logs bytes.Buffer
		stop := daemon(t, &logs, rs, 2, true, func(_ context.Context, repo config.Repository, _ *slog.Logger) (backup.Result, error) {
			if repo.Output == "/backups/1" {
				return backup.Result{}, errors.New("git fetch: exit status 128")
			}
			return backup.Result{Status: backup.Unchanged}, nil
		})
		time.Sleep(2500 * time.Millisecond)
		stop()
		if got, want := pings.get("/0"), []time.Duration{0, time.Second, 2 * time.Second}; !slices.Equal(got, want) {
			t.Errorf("pinged at %v, want %v", got, want)
		}
		if got := pings.get("/1"); got != nil {
			t.Errorf("a repository whose backups fail pinged at %v", got)
		}
	})
}

// Stopping gives up a ping that gets no answer, and says so before the daemon
// ends.
func TestRunDaemonStopsPing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answerPings(t, func(r *http.Request) (*http.Response, error) {
			defer time.Sleep(time.Millisecond) // for the daemon to end first, if it doesn't wait
			return noAnswer(r)
		})
		rs := pinged(1)
		rs[0].Schedule = "0 0 * * *"
		var logs bytes.Buffer
		start := time.Now()
		stop := daemon(t, &logs, rs, 1, true, func(context.Context, config.Repository, *slog.Logger) (backup.Result, error) {
			return backup.Result{Status: backup.Unchanged}, nil
		})
		time.Sleep(time.Second)
		if code, took := stop(), time.Since(start); code != exitOK || took != time.Second+time.Millisecond {
			t.Errorf("exit code %d after %v, want %d after 1.001s", code, took, exitOK)
		}
		if want := `level=WARN msg="can't ping" output=/backups/0 input=https://example.com/0.git url=https://ping.example.com/xxxxx err="context canceled"`; !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, logs.String())
		}
	})
}
