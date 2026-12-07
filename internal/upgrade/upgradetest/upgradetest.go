// Package upgradetest serves fake GitHub Releases for device-slot (the
// releases/latest redirect and release downloads) on a loopback httptest server, so version-check and upgrade tests never reach the
// real network.
package upgradetest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/loaful/device-slot/internal/upgrade"
)

// Entry is one tar entry; Link makes it a symlink.
type Entry struct {
	Name string
	Body string
	Link string
	Mode int64
}

// Release describes what the fake feed publishes.
type Release struct {
	Tag string
	// Entries override the tarball; nil builds dist.sh's shape around Binary.
	Entries []Entry
	// Binary is the device-slot file inside the default tarball.
	Binary string
	// Sums overrides the SHA256SUMS body; nil computes the real one.
	Sums *string
	// GOOS and GOARCH name the published platform.
	GOOS, GOARCH string
	// OnLatest, when set, runs before the releases/latest redirect is served
	// (a hook for interleavings such as another upgrade finishing meanwhile).
	OnLatest func()
}

// Server is a running fake feed.
type Server struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

// Hits counts requests to path.
func (s *Server) Hits(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

// Downloads counts requests under /<repo>/releases/download/.
func (s *Server) Downloads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for p, c := range s.hits {
		if strings.Contains(p, "/releases/download/") {
			n += c
		}
	}
	return n
}

// Source points an upgrade.Source at the fake feed.
func (s *Server) Source() *upgrade.Source {
	return &upgrade.Source{Base: s.URL, Client: s.Client(), UserAgent: "device-slot/test"}
}

// ScriptReporting is a /bin/sh "device-slot" whose `version --json` reports v.
func ScriptReporting(v string) string {
	return "#!/bin/sh\nprintf '%s\\n' '{\"ok\":true,\"v\":1,\"data\":{\"name\":\"device-slot\",\"version\":\"" + v + "\"}}'\n"
}

// Tarball builds a gzipped tar of entries.
func Tarball(t testing.TB, entries []Entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.Name, Mode: e.Mode, Size: int64(len(e.Body)), Typeflag: tar.TypeReg}
		switch {
		case e.Link != "":
			hdr.Typeflag, hdr.Linkname, hdr.Size = tar.TypeSymlink, e.Link, 0
		case strings.HasSuffix(e.Name, "/"):
			hdr.Typeflag, hdr.Size = tar.TypeDir, 0
		}
		if hdr.Mode == 0 {
			hdr.Mode = 0o755
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.Body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// DistEntries is scripts/dist.sh's tarball layout around binary.
func DistEntries(tag, goos, goarch, binary string) []Entry {
	pkg := strings.TrimSuffix(upgrade.AssetName(tag, goos, goarch), ".tar.gz")
	return []Entry{
		{Name: pkg + "/"},
		{Name: pkg + "/device-slot", Body: binary},
		{Name: pkg + "/adb-slot", Link: "device-slot"},
		{Name: pkg + "/README.md", Body: "# device-slot\n", Mode: 0o644},
	}
}

// Serve starts the fake feed for rel; it stops with the test.
func Serve(t testing.TB, rel Release) *Server {
	t.Helper()
	asset := upgrade.AssetName(rel.Tag, rel.GOOS, rel.GOARCH)
	entries := rel.Entries
	if entries == nil {
		entries = DistEntries(rel.Tag, rel.GOOS, rel.GOARCH, rel.Binary)
	}
	tarball := Tarball(t, entries)
	sum := sha256.Sum256(tarball)
	sums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset)
	if rel.Sums != nil {
		sums = *rel.Sums
	}
	files := map[string][]byte{
		"/" + upgrade.Repo + "/releases/download/" + rel.Tag + "/" + asset:                 tarball,
		"/" + upgrade.Repo + "/releases/download/" + rel.Tag + "/" + upgrade.ChecksumsName: []byte(sums),
	}
	s := &Server{hits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		s.mu.Unlock()
		if r.URL.Path == "/"+upgrade.Repo+"/releases/latest" {
			if rel.OnLatest != nil {
				rel.OnLatest()
			}
			http.Redirect(w, r, "/"+upgrade.Repo+"/releases/tag/"+rel.Tag, http.StatusFound)
			return
		}
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(s.Close)
	return s
}
