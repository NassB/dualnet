package download

import (
	"bytes"
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NassB/dualnet/internal/links"
	"github.com/NassB/dualnet/internal/ratelimit"
)

// slowWriter throttles responses so the two simulated links have different speeds.
type slowWriter struct {
	w     http.ResponseWriter
	delay time.Duration
}

func (s slowWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := min(len(p), 32<<10)
		k, err := s.w.Write(p[:n])
		total += k
		if err != nil {
			return total, err
		}
		p = p[n:]
		time.Sleep(s.delay)
	}
	return total, nil
}

func TestRunIntegrity(t *testing.T) {
	data := make([]byte, 20<<20+12345)
	rand.Read(data)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Link "slow" dials from 127.0.0.2: throttle it.
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		var d time.Duration
		if host == "127.0.0.2" {
			d = 2 * time.Millisecond
		}
		http.ServeContent(slowResp{w, d}, r, "f", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()

	ls := []*links.Link{links.New("fast", net.IPv4(127, 0, 0, 1)), links.New("slow", net.IPv4(127, 0, 0, 2))}
	for i := 0; i < 5; i++ {
		out := filepath.Join(t.TempDir(), "out")
		err := Run(context.Background(), ls, Options{URL: srv.URL, Output: out, ChunkSize: 2 << 20, WorkersPerLnk: 4})
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		got, _ := os.ReadFile(out)
		if !bytes.Equal(got, data) {
			t.Fatalf("run %d: content mismatch (len %d vs %d)", i, len(got), len(data))
		}
	}
}

type slowResp struct {
	http.ResponseWriter
	delay time.Duration
}

func (s slowResp) Write(p []byte) (int, error) {
	return slowWriter{s.ResponseWriter, s.delay}.Write(p)
}

// A server without range requests nor a size, like most small text files:
// the UI must still get the file name, the size and the bytes received, and a
// name another download is already writing gets " (2)".
func TestSingleLinkStatsAndFreeName(t *testing.T) {
	body := bytes.Repeat([]byte("User-agent: *\n"), 80)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.(http.Flusher).Flush() // chunked: no Content-Length, no Accept-Ranges
		w.Write(body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	release, err := claim(filepath.Join(dir, "robots.txt")) // another download is writing it
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	var st Stats
	ls := []*links.Link{links.New("lo", net.IPv4(127, 0, 0, 1))}
	if err := Run(context.Background(), ls, Options{URL: srv.URL + "/robots.txt", OutDir: dir, ChunkSize: 2 << 20, WorkersPerLnk: 2, Quiet: true, Stats: &st}); err != nil {
		t.Fatal(err)
	}
	file, size, per := st.Snapshot()
	if want := filepath.Join(dir, "robots (2).txt"); file != want {
		t.Errorf("file %q, want %q", file, want)
	}
	if size != int64(len(body)) || len(per) != 1 || per[0] != int64(len(body)) {
		t.Errorf("size %d, per link %v, want %d", size, per, len(body))
	}
	if got, _ := os.ReadFile(file); !bytes.Equal(got, body) {
		t.Errorf("content: %d bytes", len(got))
	}
}

func TestClaimFree(t *testing.T) {
	dir := t.TempDir()
	var outs []string
	for i := 0; i < 3; i++ {
		out, release, err := claimFree(dir, "a.tar.gz", "http://host/a.tar.gz")
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		outs = append(outs, filepath.Base(out))
	}
	if outs[0] != "a.tar.gz" || outs[1] != "a.tar (2).gz" || outs[2] != "a.tar (3).gz" {
		t.Errorf("names: %v", outs)
	}
}

// A capped download of 2 MB at 8 Mb/s (1 MB/s) takes about 2 s; the cap can
// also be changed while it runs.
func TestRunLimit(t *testing.T) {
	data := make([]byte, 2<<20)
	rand.Read(data)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	ls := []*links.Link{links.New("lo", net.IPv4(127, 0, 0, 1))}
	lim := &ratelimit.Bucket{}
	lim.Set(8e6 / 8)
	out := filepath.Join(t.TempDir(), "out")
	start := time.Now()
	if err := Run(context.Background(), ls, Options{URL: srv.URL, Output: out, ChunkSize: 1 << 20, WorkersPerLnk: 2, Limit: lim}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 1200*time.Millisecond || d > 6*time.Second {
		t.Fatalf("capped download took %v, expected about 2 s", d)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
}

// Two addresses whose files have the same name, one after the other: the
// finished file of the first must stay as it is.
func TestFinishedFileIsNotReplaced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader([]byte("content of "+r.URL.Path)))
	}))
	defer srv.Close()
	dir := t.TempDir()
	ls := []*links.Link{links.New("lo", net.IPv4(127, 0, 0, 1))}
	for _, p := range []string{"/a/setup.bin", "/b/setup.bin"} {
		if err := Run(context.Background(), ls, Options{URL: srv.URL + p, OutDir: dir, ChunkSize: 1 << 20, WorkersPerLnk: 1, Quiet: true}); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{"setup.bin": "content of /a/setup.bin", "setup (2).bin": "content of /b/setup.bin"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); string(got) != want {
			t.Errorf("%s: %q (%v), want %q", name, got, err, want)
		}
	}
}

// A finished file can itself be called like the working files of another
// download: it must not be used as such.
func TestFinishedFileNamedLikeAWorkingFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader([]byte("new")))
	}))
	defer srv.Close()
	ls := []*links.Link{links.New("lo", net.IPv4(127, 0, 0, 1))}
	for _, sfx := range []string{partSuffix, stateSuffix, stateSuffix + ".tmp"} {
		dir := t.TempDir()
		old := filepath.Join(dir, "report.bin"+sfx)
		if err := os.WriteFile(old, []byte(`{"mine": true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := Run(context.Background(), ls, Options{URL: srv.URL + "/report.bin", OutDir: dir, ChunkSize: 1 << 20, WorkersPerLnk: 1, Quiet: true}); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(old); string(got) != `{"mine": true}` {
			t.Errorf("report.bin%s: %q (%v)", sfx, got, err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "report (2).bin")); string(got) != "new" {
			t.Errorf("with report.bin%s, report (2).bin: %q (%v)", sfx, got, err)
		}
	}
}

// An interrupted download keeps its .part when another address with the same
// file name is downloaded meanwhile, and starting its address again continues it.
// The server of "/plain/" gives no validator: that download cannot be continued,
// but its name is still taken.
func TestPartialFileIsNotReplaced(t *testing.T) {
	for _, kind := range []string{"/etag/", "/plain/"} {
		t.Run(kind[1:len(kind)-1], func(t *testing.T) {
			long := make([]byte, 6<<20)
			rand.Read(long)
			var delay atomic.Int64
			delay.Store(int64(10 * time.Millisecond))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/other/x.bin" {
					http.ServeContent(w, r, "", time.Time{}, bytes.NewReader([]byte("other")))
					return
				}
				if kind == "/etag/" {
					w.Header().Set("ETag", `"v1"`)
				}
				http.ServeContent(slowResp{w, time.Duration(delay.Load())}, r, "", time.Time{}, bytes.NewReader(long))
			}))
			defer srv.Close()
			dir := t.TempDir()
			ls := []*links.Link{links.New("lo", net.IPv4(127, 0, 0, 1))}
			run := func(ctx context.Context, path string, st *Stats) error {
				return Run(ctx, ls, Options{URL: srv.URL + path, OutDir: dir, ChunkSize: 1 << 20, WorkersPerLnk: 2, Quiet: true, Stats: st})
			}

			ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
			err := run(ctx, kind+"x.bin", nil)
			cancel()
			if err == nil {
				t.Fatal("the first run should have been interrupted")
			}
			part := filepath.Join(dir, "x.bin"+partSuffix)
			before, err := os.ReadFile(part)
			if err != nil {
				t.Fatal(err)
			}

			if err := run(context.Background(), "/other/x.bin", nil); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "x (2).bin")); string(got) != "other" {
				t.Errorf("x (2).bin: %q (%v)", got, err)
			}
			if after, err := os.ReadFile(part); !bytes.Equal(after, before) {
				t.Fatalf("the partial file changed (%v)", err)
			}

			delay.Store(0)
			var st Stats
			if err := run(context.Background(), kind+"x.bin", &st); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "x.bin")); !bytes.Equal(got, long) {
				t.Errorf("x.bin: %d bytes, wrong content (%v)", len(got), err)
			}
			if resumed := st.Resumed() > 0; resumed != (kind == "/etag/") {
				t.Errorf("resumed %d bytes", st.Resumed())
			}
			if es, _ := os.ReadDir(dir); len(es) != 2 {
				t.Errorf("left in the folder: %v", es)
			}
		})
	}
}

// A server without range requests that answers the first request, then fails:
// its error page must not be saved as the finished file.
func TestSingleLinkRefusesErrorPage(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) > 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		w.Write([]byte("<html>whatever</html>"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	ls := []*links.Link{links.New("lo", net.IPv4(127, 0, 0, 1))}
	if err := Run(context.Background(), ls, Options{URL: srv.URL + "/f.bin", OutDir: dir, ChunkSize: 1 << 20, WorkersPerLnk: 1, Quiet: true}); err == nil {
		t.Error("an HTTP 503 was reported as a finished download")
	}
	if got, err := os.ReadFile(filepath.Join(dir, "f.bin")); err == nil {
		t.Errorf("saved as f.bin: %q", got)
	}
}

// A server without range requests is read over one link only: the next one is
// used when the first cannot connect.
func TestSingleLinkFailover(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hello")) }))
	defer srv.Close()
	ls := []*links.Link{
		links.New("dead", net.IPv4(192, 0, 2, 1)), // not an address of this PC: connecting fails
		links.New("lo", net.IPv4(127, 0, 0, 1)),
	}
	out := filepath.Join(t.TempDir(), "f.bin")
	var st Stats
	if err := Run(context.Background(), ls, Options{URL: srv.URL, Output: out, ChunkSize: 1 << 20, WorkersPerLnk: 1, Quiet: true, Stats: &st}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(out); string(got) != "hello" {
		t.Errorf("content %q", got)
	}
	if _, _, per := st.Snapshot(); per[0] != 0 || per[1] != 5 {
		t.Errorf("bytes per link: %v", per)
	}
}
