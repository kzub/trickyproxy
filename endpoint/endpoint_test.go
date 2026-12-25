package endpoint

import (
	"bufio"
	"io"
	"io/ioutil"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestInstance(addr string) *Instance {
	host, port, _ := net.SplitHostPort(addr)
	return New(host, port, "http", "", nil, nil, nil, time.Second)
}

func TestHopByHopHeadersAreNotForwarded(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	rq := httptest.NewRequest("GET", "/riak/b/k", nil)
	rq.Header.Set("Connection", "close, X-Hop")
	hop := []string{"Connection", "X-Hop", "Keep-Alive", "Proxy-Connection", "Te", "Upgrade"}
	for _, name := range hop[1:] {
		rq.Header.Set(name, "v")
	}
	rq.Header.Set("X-Riak-Vclock", "vc")

	if _, _, err := newTestInstance(u.Host).Do(rq); err != nil {
		t.Fatal(err)
	}
	for _, name := range hop {
		if v, ok := got[name]; ok {
			t.Errorf("%s reached the target: %q", name, v)
		}
		if rq.Header.Get(name) == "" {
			t.Errorf("%s was removed from the client's own request", name)
		}
	}
	if got.Get("X-Riak-Vclock") != "vc" {
		t.Errorf("X-Riak-Vclock was not forwarded: %v", got)
	}
}

// The server answers one request on its first connection and closes it on the second one, like
// Riak closing a connection the client still keeps. The proxy's own retry sleeps 500 ms.
func TestGetOnClosedConnectionIsRepeatedWithoutPause(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for first := true; ; first = false {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func(limited bool) {
				defer conn.Close()
				rd := bufio.NewReader(conn)
				for n := 0; ; n++ {
					if _, err := http.ReadRequest(rd); err != nil || (limited && n == 1) {
						return
					}
					io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
				}
			}(first)
		}
	}()

	inst := newTestInstance(l.Addr().String())
	for i := 0; i < 2; i++ {
		start := time.Now()
		_, body, err := inst.Do(httptest.NewRequest("GET", "/riak/b/k", nil))
		if err != nil || string(body) != "ok" {
			t.Fatalf("request %d: body %q, error %v", i, body, err)
		}
		if d := time.Since(start); d >= 500*time.Millisecond {
			t.Errorf("request %d took %v: the proxy slept before the retry", i, d)
		}
	}
}

func TestBodyIsForwarded(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := ioutil.ReadAll(r.Body)
		got = string(b)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	if _, _, err := newTestInstance(u.Host).Post("/riak/b/k", http.Header{}, []byte("value")); err != nil {
		t.Fatal(err)
	}
	if got != "value" {
		t.Errorf("the target got body %q", got)
	}
}

func TestParallelRequestsReuseConnections(t *testing.T) {
	const parallel = 50
	var opened int32
	var inFlight sync.WaitGroup // holds every answer until all the requests of a round have arrived
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inFlight.Done()
		inFlight.Wait()
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt32(&opened, 1)
		}
	}
	srv.Start()
	defer srv.Close()
	inst := newTestInstance(srv.Listener.Addr().String())

	for round := 0; round < 2; round++ {
		inFlight.Add(parallel)
		var clients sync.WaitGroup
		for i := 0; i < parallel; i++ {
			clients.Add(1)
			go func() {
				defer clients.Done()
				if _, _, err := inst.Do(httptest.NewRequest("GET", "/riak/b/k", nil)); err != nil {
					t.Error(err)
				}
			}()
		}
		clients.Wait()
	}
	if n := atomic.LoadInt32(&opened); n != parallel {
		t.Errorf("%d connections for two rounds of %d parallel requests, want %d", n, parallel, parallel)
	}
}
