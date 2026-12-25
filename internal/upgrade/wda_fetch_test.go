package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
)

type syntheticTarEntry struct {
	Name     string
	Typeflag byte
	Body     []byte
	Linkname string
	Mode     int64
}

func buildSyntheticTarGz(t *testing.T, entries []syntheticTarEntry) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		mode := e.Mode
		if mode == 0 {
			if e.Typeflag == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     e.Name,
			Typeflag: e.Typeflag,
			Size:     int64(len(e.Body)),
			Linkname: e.Linkname,
			Mode:     mode,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if len(e.Body) > 0 {
			if _, err := tw.Write(e.Body); err != nil {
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
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestFetchAndExtractWDAArchiveVerifiedAndHardened(t *testing.T) {
	t.Parallel()

	goodArchive, goodSHA := buildSyntheticTarGz(t, []syntheticTarEntry{
		{Name: "WebDriverAgent-16.15.3/", Typeflag: tar.TypeDir},
		{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/", Typeflag: tar.TypeDir},
		{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/project.pbxproj", Typeflag: tar.TypeReg, Body: []byte("// pbxproj")},
		{Name: "WebDriverAgent-16.15.3/README.md", Typeflag: tar.TypeReg, Body: []byte("WDA")},
		{Name: "WebDriverAgent-16.15.3/doc-link", Typeflag: tar.TypeSymlink, Linkname: "README.md"},
	})

	t.Run("https_verified_extracts_and_unwraps_top_dir", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(goodArchive)
		}))
		defer srv.Close()

		dest := filepath.Join(t.TempDir(), "ios", "wda", "v16.15.3", "src")
		gotDir, err := FetchAndExtractWDAArchive(context.Background(), PinnedFetchConfig{
			URL:            srv.URL + "/v16.15.3.tar.gz",
			ExpectedSHA256: goodSHA,
			DestDir:        dest,
			Client:         srv.Client(),
		})
		if err != nil {
			t.Fatalf("FetchAndExtractWDAArchive: %v", err)
		}
		if gotDir != dest {
			t.Fatalf("gotDir=%q want %q", gotDir, dest)
		}
		raw, err := os.ReadFile(filepath.Join(dest, "WebDriverAgent.xcodeproj", "project.pbxproj"))
		if err != nil || string(raw) != "// pbxproj" {
			t.Fatalf("expected extracted pbxproj, got %q err=%v", string(raw), err)
		}
	})

	t.Run("sha256_mismatch_fails_closed_without_creating_dest", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(goodArchive)
		}))
		defer srv.Close()

		dest := filepath.Join(t.TempDir(), "ios", "wda", "v16.15.3", "src")
		_, err := FetchAndExtractWDAArchive(context.Background(), PinnedFetchConfig{
			URL:            srv.URL + "/v16.15.3.tar.gz",
			ExpectedSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
			DestDir:        dest,
			Client:         srv.Client(),
		})
		if err == nil || envelope.As(err).Code != envelope.CodeReleaseVerificationFailed {
			t.Fatalf("expected release_verification_failed, got %v", err)
		}
		if _, serr := os.Lstat(dest); !os.IsNotExist(serr) {
			t.Fatalf("dest dir must not exist after failed digest verification")
		}
	})

	t.Run("https_to_http_redirect_downgrade_refused", func(t *testing.T) {
		httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(goodArchive)
		}))
		defer httpTarget.Close()
		httpsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, httpTarget.URL+"/v16.15.3.tar.gz", http.StatusFound)
		}))
		defer httpsSrv.Close()

		dest := filepath.Join(t.TempDir(), "src")
		_, err := FetchAndExtractWDAArchive(context.Background(), PinnedFetchConfig{
			URL:            httpsSrv.URL + "/redirect",
			ExpectedSHA256: goodSHA,
			DestDir:        dest,
			Client:         httpsSrv.Client(),
		})
		if err == nil {
			t.Fatalf("expected https -> http redirect downgrade to fail closed")
		}
	})

	t.Run("non_https_remote_url_refused", func(t *testing.T) {
		_, err := FetchAndExtractWDAArchive(context.Background(), PinnedFetchConfig{
			URL:            "http://example.com/v16.15.3.tar.gz",
			ExpectedSHA256: goodSHA,
			DestDir:        filepath.Join(t.TempDir(), "src"),
		})
		if err == nil || envelope.As(err).Code != envelope.CodeReleaseVerificationFailed {
			t.Fatalf("expected release_verification_failed on plain http URL, got %v", err)
		}
	})

	t.Run("hostile_tar_entries_rejected_before_extraction", func(t *testing.T) {
		cases := []struct {
			name  string
			entry syntheticTarEntry
		}{
			{name: "parent_traversal", entry: syntheticTarEntry{Name: "WebDriverAgent-16.15.3/../../escape.txt", Typeflag: tar.TypeReg, Body: []byte("x")}},
			{name: "absolute_path", entry: syntheticTarEntry{Name: "/tmp/evil.txt", Typeflag: tar.TypeReg, Body: []byte("x")}},
			{name: "escaping_symlink", entry: syntheticTarEntry{Name: "WebDriverAgent-16.15.3/out", Typeflag: tar.TypeSymlink, Linkname: "../../../etc/passwd"}},
			{name: "absolute_symlink", entry: syntheticTarEntry{Name: "WebDriverAgent-16.15.3/abs", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
			{name: "hard_link", entry: syntheticTarEntry{Name: "WebDriverAgent-16.15.3/hl", Typeflag: tar.TypeLink, Linkname: "WebDriverAgent-16.15.3/README.md"}},
			{name: "fifo", entry: syntheticTarEntry{Name: "WebDriverAgent-16.15.3/pipe", Typeflag: tar.TypeFifo}},
			{name: "char_device", entry: syntheticTarEntry{Name: "WebDriverAgent-16.15.3/dev", Typeflag: tar.TypeChar}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				entries := []syntheticTarEntry{
					{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/", Typeflag: tar.TypeDir},
					{Name: "WebDriverAgent-16.15.3/README.md", Typeflag: tar.TypeReg, Body: []byte("ok")},
					tc.entry,
				}
				raw, _ := buildSyntheticTarGz(t, entries)
				tb := filepath.Join(t.TempDir(), "hostile.tar.gz")
				if err := os.WriteFile(tb, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				dest := filepath.Join(t.TempDir(), "out")
				if _, err := ExtractWDATarGzToDir(tb, dest); err == nil || envelope.As(err).Code != envelope.CodeReleaseVerificationFailed {
					t.Fatalf("hostile case %s: expected release_verification_failed, got %v", tc.name, err)
				}
				if _, serr := os.Lstat(dest); !os.IsNotExist(serr) {
					t.Fatalf("hostile case %s: dest dir must not be created", tc.name)
				}
			})
		}
	})
}

func TestWDAArchiveIntermediateSymlinkAndFullPassGuards(t *testing.T) {
	t.Parallel()

	badCases := []struct {
		name    string
		entries []syntheticTarEntry
	}{
		{
			name: "intermediate_symlink_escape",
			entries: []syntheticTarEntry{
				{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/", Typeflag: tar.TypeDir},
				{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/project.pbxproj", Typeflag: tar.TypeReg, Body: []byte("// pbxproj")},
				{Name: "WebDriverAgent-16.15.3/a/", Typeflag: tar.TypeDir},
				{Name: "WebDriverAgent-16.15.3/a/b", Typeflag: tar.TypeSymlink, Linkname: "../.."},
				{Name: "WebDriverAgent-16.15.3/a/c", Typeflag: tar.TypeSymlink, Linkname: "b/.."},
			},
		},
		{
			name: "symlink_cycle",
			entries: []syntheticTarEntry{
				{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/", Typeflag: tar.TypeDir},
				{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/project.pbxproj", Typeflag: tar.TypeReg, Body: []byte("// pbxproj")},
				{Name: "WebDriverAgent-16.15.3/a", Typeflag: tar.TypeSymlink, Linkname: "b"},
				{Name: "WebDriverAgent-16.15.3/b", Typeflag: tar.TypeSymlink, Linkname: "a"},
			},
		},
		{
			name: "reverse_order_symlink_ancestor",
			entries: []syntheticTarEntry{
				{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/", Typeflag: tar.TypeDir},
				{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/project.pbxproj", Typeflag: tar.TypeReg, Body: []byte("// pbxproj")},
				{Name: "WebDriverAgent-16.15.3/dir/file.txt", Typeflag: tar.TypeReg, Body: []byte("ok")},
				{Name: "WebDriverAgent-16.15.3/dir", Typeflag: tar.TypeSymlink, Linkname: "."},
			},
		},
		{
			name: "duplicate_entry_path",
			entries: []syntheticTarEntry{
				{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/", Typeflag: tar.TypeDir},
				{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/project.pbxproj", Typeflag: tar.TypeReg, Body: []byte("// pbxproj")},
				{Name: "WebDriverAgent-16.15.3/dup", Typeflag: tar.TypeReg, Body: []byte("v1")},
				{Name: "WebDriverAgent-16.15.3/dup", Typeflag: tar.TypeSymlink, Linkname: "WebDriverAgent.xcodeproj"},
			},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := buildSyntheticTarGz(t, tc.entries)
			tb := filepath.Join(t.TempDir(), "bad.tar.gz")
			if err := os.WriteFile(tb, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "out")
			if _, err := ExtractWDATarGzToDir(tb, dest); err == nil || envelope.As(err).Code != envelope.CodeReleaseVerificationFailed {
				t.Fatalf("case %s: expected release_verification_failed, got %v", tc.name, err)
			}
			if _, serr := os.Lstat(dest); !os.IsNotExist(serr) {
				t.Fatalf("case %s: dest dir must not exist", tc.name)
			}
		})
	}

	t.Run("valid_nested_relative_symlink_chain_succeeds", func(t *testing.T) {
		entries := []syntheticTarEntry{
			{Name: "WebDriverAgent-16.15.3/", Typeflag: tar.TypeDir},
			{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/", Typeflag: tar.TypeDir},
			{Name: "WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/project.pbxproj", Typeflag: tar.TypeReg, Body: []byte("// pbxproj")},
			{Name: "WebDriverAgent-16.15.3/Frameworks/Foo.framework/Versions/A/Foo", Typeflag: tar.TypeReg, Body: []byte("lib")},
			{Name: "WebDriverAgent-16.15.3/Frameworks/Foo.framework/Versions/Current", Typeflag: tar.TypeSymlink, Linkname: "A"},
			{Name: "WebDriverAgent-16.15.3/Frameworks/Foo.framework/Foo", Typeflag: tar.TypeSymlink, Linkname: "Versions/Current/Foo"},
		}
		raw, _ := buildSyntheticTarGz(t, entries)
		tb := filepath.Join(t.TempDir(), "good.tar.gz")
		if err := os.WriteFile(tb, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(t.TempDir(), "out")
		gotDir, err := ExtractWDATarGzToDir(tb, dest)
		if err != nil {
			t.Fatalf("ExtractWDATarGzToDir valid nested symlink chain failed: %v", err)
		}
		rawLib, err := os.ReadFile(filepath.Join(gotDir, "Frameworks", "Foo.framework", "Foo"))
		if err != nil || string(rawLib) != "lib" {
			t.Fatalf("nested symlink read = (%q, %v)", rawLib, err)
		}
	})
}

func TestWDAArchiveSizeOverflowAndPass1StreamBound(t *testing.T) {
	t.Parallel()

	t.Run("rejects_int64_size_sum_overflow_immediately", func(t *testing.T) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		body := bytes.Repeat([]byte("A"), 100)
		if err := tw.WriteHeader(&tar.Header{
			Name:     "WebDriverAgent-16.15.3/a.txt",
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     int64(len(body)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:     "WebDriverAgent-16.15.3/huge.bin",
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     math.MaxInt64,
			Format:   tar.FormatPAX,
		}); err != nil {
			t.Fatal(err)
		}
		// Close gzip without writing MaxInt64 bytes.
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}

		tb := filepath.Join(t.TempDir(), "overflow.tar.gz")
		if err := os.WriteFile(tb, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(t.TempDir(), "out")
		_, err := ExtractWDATarGzToDir(tb, dest)
		if err == nil || envelope.As(err).Code != envelope.CodeReleaseVerificationFailed {
			t.Fatalf("expected release_verification_failed, got %v", err)
		}
		if !strings.Contains(err.Error(), "size") {
			t.Fatalf("expected size limit error, got %q", err.Error())
		}
		if _, serr := os.Lstat(dest); !os.IsNotExist(serr) {
			t.Fatalf("dest must not be created")
		}
	})

	t.Run("pass1_gzip_bomb_hits_stream_cap", func(t *testing.T) {
		var buf bytes.Buffer
		gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		tw := tar.NewWriter(gz)
		// 8 PAX global headers of 256 KiB each = 2 MiB uncompressed, ~2 KiB compressed,
		// under maxEntries=16 and with 0 regular-file bytes. Only the Pass 1
		// io.LimitedReader cap (64 KiB + 16*4096 + 64 KiB = 192 KiB) stops it.
		bigComment := strings.Repeat("0", 256*1024)
		for i := 0; i < 8; i++ {
			if err := tw.WriteHeader(&tar.Header{
				Typeflag:   tar.TypeXGlobalHeader,
				Format:     tar.FormatPAX,
				PAXRecords: map[string]string{"comment": bigComment},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}

		tb := filepath.Join(t.TempDir(), "bomb.tar.gz")
		if err := os.WriteFile(tb, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		err = validateWDATarGzWithLimits(tb, 64<<10, 16)
		if err == nil || envelope.As(err).Code != envelope.CodeReleaseVerificationFailed {
			t.Fatalf("expected release_verification_failed, got %v", err)
		}
		if !strings.Contains(err.Error(), "uncompressed stream exceeds limit") {
			t.Fatalf("err = %q, want Pass 1 uncompressed stream limit error", err.Error())
		}
	})

	t.Run("rejects_cumulative_size_exceeding_cap_before_addition", func(t *testing.T) {
		raw, _ := buildSyntheticTarGz(t, []syntheticTarEntry{
			{Name: "WebDriverAgent-16.15.3/a.bin", Typeflag: tar.TypeReg, Body: bytes.Repeat([]byte("A"), 40<<10)},
			{Name: "WebDriverAgent-16.15.3/b.bin", Typeflag: tar.TypeReg, Body: bytes.Repeat([]byte("B"), 40<<10)},
		})
		tb := filepath.Join(t.TempDir(), "cum.tar.gz")
		if err := os.WriteFile(tb, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		err := validateWDATarGzWithLimits(tb, 64<<10, 16)
		if err == nil || envelope.As(err).Code != envelope.CodeReleaseVerificationFailed {
			t.Fatalf("expected release_verification_failed, got %v", err)
		}
		if !strings.Contains(err.Error(), "exceeds extracted size limit") {
			t.Fatalf("err = %q, want extracted size limit error", err.Error())
		}
	})
}
