package main

import (
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/kzub/trickyproxy/endpoint"
	"github.com/kzub/trickyproxy/negativecache"
)

type fakeValue struct {
	vclock string
	body   string
}

// fakeRiak keeps values by path and, like Riak, adds its node to the vclock of a stored value.
type fakeRiak struct {
	node        string
	rejectStore bool
	mu          sync.Mutex
	values      map[string]fakeValue
	gets        int
}

func newFakeRiak(node string) *fakeRiak {
	return &fakeRiak{node: node, values: map[string]fakeValue{}}
}

func (f *fakeRiak) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == "GET" {
		f.gets++
		v, ok := f.values[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("X-Riak-Vclock", v.vclock)
		w.Write([]byte(v.body))
		return
	}
	if f.rejectStore {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	body, _ := ioutil.ReadAll(r.Body)
	f.values[r.URL.Path] = fakeValue{vclock: r.Header.Get("X-Riak-Vclock") + "+" + f.node, body: string(body)}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeRiak) value(path string) (fakeValue, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.values[path], f.gets
}

func newTestEndpoint(t *testing.T, h http.Handler) *endpoint.Instance {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return endpoint.New(u.Hostname(), u.Port(), "http", "", nil, nil, nil, time.Second)
}

// useRiakMode switches the hooks to riak mode for one test.
func useRiakMode(t *testing.T) {
	need, post, after := isNeedProxyPass, postProcess, responseAfterStore
	ue, he, hd := urlEncoder, headerEncoder, headerDecoder
	t.Cleanup(func() {
		isNeedProxyPass, postProcess, responseAfterStore = need, post, after
		urlEncoder, headerEncoder, headerDecoder = ue, he, hd
	})
	setRiakProxyMode()
}

func newTestProxy(t *testing.T, donor, target *fakeRiak) http.HandlerFunc {
	donors := endpoint.NewInstances()
	donors.Add(newTestEndpoint(t, donor).MakeReadOnly())
	return makeHandler(donors, newTestEndpoint(t, target), "", "", negativecache.New(0))
}

func get(proxy http.HandlerFunc, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	proxy(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

func TestRiakDonorGetServesTargetCopy(t *testing.T) {
	useRiakMode(t)
	donor := newFakeRiak("donor")
	donor.values["/riak/b/k"] = fakeValue{vclock: "vc", body: "v"}
	target := newFakeRiak("target")
	proxy := newTestProxy(t, donor, target)

	first := get(proxy, "/riak/b/k")
	stored, gets := target.value("/riak/b/k")
	if first.Code != http.StatusOK || first.Body.String() != "v" {
		t.Fatalf("first GET: %d %q", first.Code, first.Body.String())
	}
	if got := first.Header().Get("X-Riak-Vclock"); got != "vc+target" || stored.vclock != got {
		t.Fatalf("first GET vclock %q, target holds %q", got, stored.vclock)
	}
	if gets != 2 {
		t.Fatalf("first GET: %d target GETs, want miss + read-back", gets)
	}

	second := get(proxy, "/riak/b/k")
	_, gets = target.value("/riak/b/k")
	if got := second.Header().Get("X-Riak-Vclock"); got != "vc+target" || gets != 3 {
		t.Fatalf("second GET: vclock %q, %d target GETs in total", got, gets)
	}
}

func TestRiakDonorGetFallsBackWhenStoreFails(t *testing.T) {
	useRiakMode(t)
	donor := newFakeRiak("donor")
	donor.values["/riak/b/k"] = fakeValue{vclock: "vc", body: "v"}
	target := newFakeRiak("target")
	target.rejectStore = true

	rec := get(newTestProxy(t, donor, target), "/riak/b/k")
	if rec.Code != http.StatusOK || rec.Body.String() != "v" || rec.Header().Get("X-Riak-Vclock") != "vc" {
		t.Fatalf("got %d %q vclock %q, want the donor's response", rec.Code, rec.Body.String(), rec.Header().Get("X-Riak-Vclock"))
	}
}

func TestHTTPDonorGetServesDonorResponse(t *testing.T) {
	donor := newFakeRiak("donor")
	donor.values["/k"] = fakeValue{vclock: "vc", body: "v"}
	target := newFakeRiak("target")

	rec := get(newTestProxy(t, donor, target), "/k")
	stored, gets := target.value("/k")
	if rec.Code != http.StatusOK || rec.Header().Get("X-Riak-Vclock") != "vc" || stored.body != "v" || gets != 1 {
		t.Fatalf("got %d vclock %q, stored %q, %d target GETs; want the donor's response, stored, no read-back",
			rec.Code, rec.Header().Get("X-Riak-Vclock"), stored.body, gets)
	}
}
