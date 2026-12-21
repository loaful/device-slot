package ioscap_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ioscap"
)

func buildTarBytes(t *testing.T, gz bool, entries []struct {
	hdr  tar.Header
	body []byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	var tw *tar.Writer
	var gw *gzip.Writer
	if gz {
		gw = gzip.NewWriter(&buf)
		tw = tar.NewWriter(gw)
	} else {
		tw = tar.NewWriter(&buf)
	}
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("tar write header %s: %v", h.Name, err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("tar write body %s: %v", h.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if gw != nil {
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func buildZipBytes(t *testing.T, entries []struct {
	name string
	mode fs.FileMode
	body []byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		fh := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		fh.SetMode(e.mode)
		w, err := zw.CreateHeader(fh)
		if err != nil {
			t.Fatalf("zip create %s: %v", e.name, err)
		}
		if len(e.body) > 0 {
			if _, err := w.Write(e.body); err != nil {
				t.Fatalf("zip write %s: %v", e.name, err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestStageInstallArchiveValidAndConfinement verifies Matrix Row A5 archive
// staging security: valid .app tar/tar.gz/.ipa extract through os.OpenRoot,
// while every escape or special entry type (.., absolute, escaping symlink,
// chained symlink, symlink ancestor, char/block device node, FIFO, socket, hard
// link, size cap) is rejected BEFORE any file is extracted.
func TestStageInstallArchiveValidAndConfinement(t *testing.T) {
	t.Run("valid_tar_tar_gz_and_ipa_with_internal_relative_symlink", func(t *testing.T) {
		parent := t.TempDir()
		entries := []struct {
			hdr  tar.Header
			body []byte
		}{
			{hdr: tar.Header{Name: "Sample.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
			{hdr: tar.Header{Name: "Sample.app/Versions/", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "Sample.app/Versions/A/", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "Sample.app/Versions/A/bin", Typeflag: tar.TypeReg, Mode: 0o755}, body: []byte("elf")},
			{hdr: tar.Header{Name: "Sample.app/Versions/Current", Typeflag: tar.TypeSymlink, Linkname: "A"}},
		}
		for _, tc := range []struct {
			format string
			gz     bool
		}{
			{ioscap.ArchiveFormatTar, false},
			{ioscap.ArchiveFormatTarGz, true},
		} {
			raw := buildTarBytes(t, tc.gz, entries)
			staged, err := ioscap.StageInstallArchive(parent, tc.format, bytes.NewReader(raw), 1<<20)
			if err != nil {
				t.Fatalf("StageInstallArchive(%s): %v", tc.format, err)
			}
			if filepath.Base(staged.AppPath) != "Sample.app" {
				t.Fatalf("AppPath = %q, want Sample.app", staged.AppPath)
			}
			got, err := os.ReadFile(filepath.Join(staged.AppPath, "Info.plist"))
			if err != nil || string(got) != "<plist/>" {
				t.Fatalf("staged Info.plist = (%q, %v)", got, err)
			}
			linkDest, err := os.Readlink(filepath.Join(staged.AppPath, "Versions", "Current"))
			if err != nil || linkDest != "A" {
				t.Fatalf("staged relative symlink = (%q, %v)", linkDest, err)
			}
			staged.Cleanup()
			if _, err := os.Stat(staged.StageDir); !os.IsNotExist(err) {
				t.Fatalf("StageDir not cleaned up: %v", err)
			}
		}

		// Valid .ipa (zip with Payload/Sample.app + relative symlink)
		ipaRaw := buildZipBytes(t, []struct {
			name string
			mode fs.FileMode
			body []byte
		}{
			{name: "Payload/", mode: fs.ModeDir | 0o755},
			{name: "Payload/Sample.app/", mode: fs.ModeDir | 0o755},
			{name: "Payload/Sample.app/Info.plist", mode: 0o644, body: []byte("<plist/>")},
			{name: "Payload/Sample.app/Cur", mode: fs.ModeSymlink | 0o777, body: []byte("Info.plist")},
		})
		stagedIPA, err := ioscap.StageInstallArchive(parent, ioscap.ArchiveFormatIPA, bytes.NewReader(ipaRaw), 1<<20)
		if err != nil {
			t.Fatalf("StageInstallArchive(ipa): %v", err)
		}
		if filepath.Base(stagedIPA.AppPath) != "Sample.app" {
			t.Fatalf("IPA AppPath = %q, want Sample.app", stagedIPA.AppPath)
		}
		stagedIPA.Cleanup()
	})

	t.Run("tar_rejects_escapes_and_special_entry_types_with_zero_leftovers", func(t *testing.T) {
		badCases := []struct {
			name    string
			entries []struct {
				hdr  tar.Header
				body []byte
			}
		}{
			{
				name: "dotdot_path_traversal",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("ok")},
					{hdr: tar.Header{Name: "Sample.app/../../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("bad")},
				},
			},
			{
				name: "absolute_path",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "/tmp/pwn.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("bad")},
				},
			},
			{
				name: "escaping_relative_symlink",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/link", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"}},
				},
			},
			{
				name: "absolute_symlink",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
				},
			},
			{
				name: "symlink_ancestor_write",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/sub", Typeflag: tar.TypeSymlink, Linkname: "."}},
					{hdr: tar.Header{Name: "Sample.app/sub/evil.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("bad")},
				},
			},
			{
				name: "char_device_node",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/devnull", Typeflag: tar.TypeChar, Mode: 0o666, Devmajor: 1, Devminor: 3}},
				},
			},
			{
				name: "block_device_node",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/disk", Typeflag: tar.TypeBlock, Mode: 0o660, Devmajor: 8, Devminor: 0}},
				},
			},
			{
				name: "fifo_named_pipe",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/pipe", Typeflag: tar.TypeFifo, Mode: 0o644}},
				},
			},
			{
				name: "hard_link",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/a", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")},
					{hdr: tar.Header{Name: "Sample.app/b", Typeflag: tar.TypeLink, Linkname: "Sample.app/a"}},
				},
			},
		}

		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				parent := t.TempDir()
				raw := buildTarBytes(t, false, tc.entries)
				staged, err := ioscap.StageInstallArchive(parent, ioscap.ArchiveFormatTar, bytes.NewReader(raw), 1<<20)
				if err == nil {
					staged.Cleanup()
					t.Fatalf("StageInstallArchive(%s) unexpectedly succeeded", tc.name)
				}
				if envelope.As(err).Code != envelope.CodeInvalidInput {
					t.Fatalf("StageInstallArchive(%s) code = %s, want invalid_input (%v)", tc.name, envelope.As(err).Code, err)
				}
				// Ensure failed staging left ZERO files behind in parent.
				ents, _ := os.ReadDir(parent)
				if len(ents) != 0 {
					t.Fatalf("failed staging left %d entries in parent: %v", len(ents), ents)
				}
			})
		}
	})

	t.Run("zip_ipa_rejects_escapes_devices_fifos_sockets_and_size_cap", func(t *testing.T) {
		badZip := []struct {
			name    string
			maxCap  int64
			entries []struct {
				name string
				mode fs.FileMode
				body []byte
			}
		}{
			{
				name:   "dotdot_traversal",
				maxCap: 1 << 20,
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/Sample.app/../../evil.txt", mode: 0o644, body: []byte("bad")},
				},
			},
			{
				name:   "escaping_symlink",
				maxCap: 1 << 20,
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/Sample.app/link", mode: fs.ModeSymlink | 0o777, body: []byte("../../../etc/hosts")},
				},
			},
			{
				name:   "device_node",
				maxCap: 1 << 20,
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/Sample.app/dev", mode: fs.ModeDevice | fs.ModeCharDevice | 0o666},
				},
			},
			{
				name:   "fifo_pipe",
				maxCap: 1 << 20,
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/Sample.app/fifo", mode: fs.ModeNamedPipe | 0o644},
				},
			},
			{
				name:   "unix_socket",
				maxCap: 1 << 20,
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/Sample.app/sock", mode: fs.ModeSocket | 0o600},
				},
			},
			{
				name:   "exceeds_uncompressed_cap",
				maxCap: 1024,
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/Sample.app/big.bin", mode: 0o644, body: bytes.Repeat([]byte("A"), 4096)},
				},
			},
		}

		for _, tc := range badZip {
			t.Run(tc.name, func(t *testing.T) {
				parent := t.TempDir()
				raw := buildZipBytes(t, tc.entries)
				staged, err := ioscap.StageInstallArchive(parent, ioscap.ArchiveFormatIPA, bytes.NewReader(raw), tc.maxCap)
				if err == nil {
					staged.Cleanup()
					t.Fatalf("StageInstallArchive(ipa/%s) unexpectedly succeeded", tc.name)
				}
				if envelope.As(err).Code != envelope.CodeInvalidInput {
					t.Fatalf("StageInstallArchive(ipa/%s) code = %s, want invalid_input (%v)", tc.name, envelope.As(err).Code, err)
				}
				ents, _ := os.ReadDir(parent)
				if len(ents) != 0 {
					t.Fatalf("failed IPA staging left entries: %v", ents)
				}
			})
		}
	})
}

func TestValidateGuardsBundleIDEnvAndRelPath(t *testing.T) {
	for _, bad := range []string{"", "single", "com.apple.Preferences", "COM.APPLE.springboard", "com.facebook.WebDriverAgentRunner.xctrunner", "com.loaful.device-slot.wda.runner", "com.example/bad", "com.example..bad"} {
		if err := ioscap.ValidateBundleID(bad); err == nil {
			t.Errorf("ValidateBundleID(%q) succeeded, want error", bad)
		}
	}
	if err := ioscap.ValidateBundleID("com.example.my-app"); err != nil {
		t.Errorf("ValidateBundleID(valid): %v", err)
	}

	if err := ioscap.ValidateEnv(map[string]string{"DYLD_INSERT_LIBRARIES": "/tmp/x.dylib"}); envelope.As(err).Code != envelope.CodeGuardRefused {
		t.Errorf("ValidateEnv(DYLD_*) = %v, want guard_refused", err)
	}
	if err := ioscap.ValidateEnv(map[string]string{"bad-key": "1"}); envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Errorf("ValidateEnv(bad-key) = %v, want invalid_input", err)
	}
	if err := ioscap.ValidateEnv(map[string]string{"FOO_1": "bar"}); err != nil {
		t.Errorf("ValidateEnv(valid) = %v", err)
	}

	for _, bad := range []string{"", "/", "/etc/passwd", "..", "a/../b", `a\b`, "a\x00b", "."} {
		if _, err := ioscap.ValidateRelPath(bad); err == nil {
			t.Errorf("ValidateRelPath(%q) succeeded, want error", bad)
		}
	}
	if got, err := ioscap.ValidateRelPath("Documents/state.json"); err != nil || got != "Documents/state.json" {
		t.Errorf("ValidateRelPath(valid) = (%q, %v)", got, err)
	}
}

func TestStageInstallArchiveIntermediateSymlinkAndFullPassGuards(t *testing.T) {
	t.Run("tar_and_targz_reject_intermediate_symlink_reverse_ancestor_duplicate_and_symlink_app", func(t *testing.T) {
		badCases := []struct {
			name        string
			wantContain string
			entries     []struct {
				hdr  tar.Header
				body []byte
			}
		}{
			{
				name:        "intermediate_symlink_escape",
				wantContain: "escapes staging root",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
					{hdr: tar.Header{Name: "Sample.app/a/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "Sample.app/a/b", Typeflag: tar.TypeSymlink, Linkname: "../.."}},
					{hdr: tar.Header{Name: "Sample.app/a/c", Typeflag: tar.TypeSymlink, Linkname: "b/.."}},
				},
			},
			{
				name:        "intermediate_symlink_escape_plan_example",
				wantContain: "escapes staging root",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
					{hdr: tar.Header{Name: "a/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "a/b", Typeflag: tar.TypeSymlink, Linkname: ".."}},
					{hdr: tar.Header{Name: "a/c", Typeflag: tar.TypeSymlink, Linkname: "b/../.."}},
				},
			},
			{
				name:        "intermediate_symlink_cycle",
				wantContain: "cycle",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
					{hdr: tar.Header{Name: "Sample.app/x", Typeflag: tar.TypeSymlink, Linkname: "y"}},
					{hdr: tar.Header{Name: "Sample.app/y", Typeflag: tar.TypeSymlink, Linkname: "x/sub"}},
				},
			},
			{
				name:        "reverse_order_symlink_ancestor",
				wantContain: "symlink ancestor",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
					{hdr: tar.Header{Name: "Sample.app/dir/file.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("ok")},
					{hdr: tar.Header{Name: "Sample.app/dir", Typeflag: tar.TypeSymlink, Linkname: "."}},
				},
			},
			{
				name:        "duplicate_entry_file_and_symlink",
				wantContain: "duplicate entry",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
					{hdr: tar.Header{Name: "Sample.app/dup", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v1")},
					{hdr: tar.Header{Name: "Sample.app/dup", Typeflag: tar.TypeSymlink, Linkname: "Info.plist"}},
				},
			},
			{
				name:        "duplicate_entry_symlink_then_file_overwrite",
				wantContain: "duplicate entry",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
					{hdr: tar.Header{Name: "Sample.app/dup", Typeflag: tar.TypeSymlink, Linkname: "Info.plist"}},
					{hdr: tar.Header{Name: "Sample.app/dup", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("clobber")},
				},
			},
			{
				name:        "duplicate_regular_files",
				wantContain: "duplicate entry",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Sample.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("a")},
					{hdr: tar.Header{Name: "./Sample.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("b")},
				},
			},
			{
				name:        "symlinked_app_bundle",
				wantContain: "symlink",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "RealDir/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "RealDir/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
					{hdr: tar.Header{Name: "Sample.app", Typeflag: tar.TypeSymlink, Linkname: "RealDir"}},
				},
			},
			{
				name:        "symlinked_app_alongside_real_app",
				wantContain: "symlink",
				entries: []struct {
					hdr  tar.Header
					body []byte
				}{
					{hdr: tar.Header{Name: "Real.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
					{hdr: tar.Header{Name: "Real.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
					{hdr: tar.Header{Name: "Alias.app", Typeflag: tar.TypeSymlink, Linkname: "Real.app"}},
				},
			},
		}

		for _, tc := range badCases {
			for _, fmtCase := range []struct {
				format string
				gz     bool
			}{
				{ioscap.ArchiveFormatTar, false},
				{ioscap.ArchiveFormatTarGz, true},
			} {
				t.Run(tc.name+"_"+fmtCase.format, func(t *testing.T) {
					parent := t.TempDir()
					raw := buildTarBytes(t, fmtCase.gz, tc.entries)
					staged, err := ioscap.StageInstallArchive(parent, fmtCase.format, bytes.NewReader(raw), 1<<20)
					if err == nil {
						staged.Cleanup()
						t.Fatalf("StageInstallArchive(%s/%s) unexpectedly succeeded", tc.name, fmtCase.format)
					}
					if envelope.As(err).Code != envelope.CodeInvalidInput {
						t.Fatalf("StageInstallArchive(%s/%s) code = %s, want invalid_input (%v)", tc.name, fmtCase.format, envelope.As(err).Code, err)
					}
					if tc.wantContain != "" && !strings.Contains(err.Error(), tc.wantContain) {
						t.Fatalf("StageInstallArchive(%s/%s) err = %q, want substring %q", tc.name, fmtCase.format, err.Error(), tc.wantContain)
					}
					ents, _ := os.ReadDir(parent)
					if len(ents) != 0 {
						t.Fatalf("failed staging left entries in parent: %v", ents)
					}
				})
			}
		}
	})

	t.Run("zip_ipa_rejects_intermediate_symlink_reverse_ancestor_duplicate_and_symlink_payload", func(t *testing.T) {
		badCases := []struct {
			name        string
			wantContain string
			entries     []struct {
				name string
				mode fs.FileMode
				body []byte
			}
		}{
			{
				name:        "intermediate_symlink_escape",
				wantContain: "escapes staging root",
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/", mode: fs.ModeDir | 0o755},
					{name: "Payload/Sample.app/", mode: fs.ModeDir | 0o755},
					{name: "Payload/Sample.app/Info.plist", mode: 0o644, body: []byte("<plist/>")},
					{name: "Payload/Sample.app/a/", mode: fs.ModeDir | 0o755},
					{name: "Payload/Sample.app/a/b", mode: fs.ModeSymlink | 0o777, body: []byte("../../..")},
					{name: "Payload/Sample.app/a/c", mode: fs.ModeSymlink | 0o777, body: []byte("b/..")},
				},
			},
			{
				name:        "reverse_order_symlink_ancestor",
				wantContain: "symlink ancestor",
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/", mode: fs.ModeDir | 0o755},
					{name: "Payload/Sample.app/", mode: fs.ModeDir | 0o755},
					{name: "Payload/Sample.app/Info.plist", mode: 0o644, body: []byte("<plist/>")},
					{name: "Payload/Sample.app/dir/file.txt", mode: 0o644, body: []byte("ok")},
					{name: "Payload/Sample.app/dir", mode: fs.ModeSymlink | 0o777, body: []byte(".")},
				},
			},
			{
				name:        "duplicate_entry_file_and_symlink",
				wantContain: "duplicate entry",
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/", mode: fs.ModeDir | 0o755},
					{name: "Payload/Sample.app/", mode: fs.ModeDir | 0o755},
					{name: "Payload/Sample.app/Info.plist", mode: 0o644, body: []byte("<plist/>")},
					{name: "Payload/Sample.app/dup", mode: 0o644, body: []byte("v1")},
					{name: "Payload/Sample.app/dup", mode: fs.ModeSymlink | 0o777, body: []byte("Info.plist")},
				},
			},
			{
				name:        "duplicate_entry_symlink_then_file_overwrite",
				wantContain: "duplicate entry",
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/", mode: fs.ModeDir | 0o755},
					{name: "Payload/Sample.app/", mode: fs.ModeDir | 0o755},
					{name: "Payload/Sample.app/Info.plist", mode: 0o644, body: []byte("<plist/>")},
					{name: "Payload/Sample.app/dup", mode: fs.ModeSymlink | 0o777, body: []byte("Info.plist")},
					{name: "Payload/Sample.app/dup", mode: 0o644, body: []byte("clobber")},
				},
			},
			{
				name:        "symlinked_payload_directory",
				wantContain: "Payload",
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "RealPayload/", mode: fs.ModeDir | 0o755},
					{name: "RealPayload/Sample.app/", mode: fs.ModeDir | 0o755},
					{name: "RealPayload/Sample.app/Info.plist", mode: 0o644, body: []byte("<plist/>")},
					{name: "Payload", mode: fs.ModeSymlink | 0o777, body: []byte("RealPayload")},
				},
			},
			{
				name:        "symlinked_app_inside_payload",
				wantContain: "symlink",
				entries: []struct {
					name string
					mode fs.FileMode
					body []byte
				}{
					{name: "Payload/", mode: fs.ModeDir | 0o755},
					{name: "RealApp/", mode: fs.ModeDir | 0o755},
					{name: "RealApp/Info.plist", mode: 0o644, body: []byte("<plist/>")},
					{name: "Payload/Sample.app", mode: fs.ModeSymlink | 0o777, body: []byte("../RealApp")},
				},
			},
		}

		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				parent := t.TempDir()
				raw := buildZipBytes(t, tc.entries)
				staged, err := ioscap.StageInstallArchive(parent, ioscap.ArchiveFormatIPA, bytes.NewReader(raw), 1<<20)
				if err == nil {
					staged.Cleanup()
					t.Fatalf("StageInstallArchive(ipa/%s) unexpectedly succeeded", tc.name)
				}
				if envelope.As(err).Code != envelope.CodeInvalidInput {
					t.Fatalf("StageInstallArchive(ipa/%s) code = %s, want invalid_input (%v)", tc.name, envelope.As(err).Code, err)
				}
				if tc.wantContain != "" && !strings.Contains(err.Error(), tc.wantContain) {
					t.Fatalf("StageInstallArchive(ipa/%s) err = %q, want substring %q", tc.name, err.Error(), tc.wantContain)
				}
				ents, _ := os.ReadDir(parent)
				if len(ents) != 0 {
					t.Fatalf("failed IPA staging left entries: %v", ents)
				}
			})
		}
	})

	t.Run("valid_nested_framework_multi_hop_symlinks_succeed", func(t *testing.T) {
		tarEntries := []struct {
			hdr  tar.Header
			body []byte
		}{
			{hdr: tar.Header{Name: "MyApp.app/", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "MyApp.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("<plist/>")},
			{hdr: tar.Header{Name: "MyApp.app/Frameworks/", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "MyApp.app/Frameworks/Foo.framework/", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "MyApp.app/Frameworks/Foo.framework/Versions/", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "MyApp.app/Frameworks/Foo.framework/Versions/A/", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "MyApp.app/Frameworks/Foo.framework/Versions/A/Foo", Typeflag: tar.TypeReg, Mode: 0o755}, body: []byte("macho")},
			{hdr: tar.Header{Name: "MyApp.app/Frameworks/Foo.framework/Versions/Current", Typeflag: tar.TypeSymlink, Linkname: "A"}},
			{hdr: tar.Header{Name: "MyApp.app/Frameworks/Foo.framework/Foo", Typeflag: tar.TypeSymlink, Linkname: "Versions/Current/Foo"}},
		}
		for _, tc := range []struct {
			format string
			gz     bool
		}{
			{ioscap.ArchiveFormatTar, false},
			{ioscap.ArchiveFormatTarGz, true},
		} {
			parent := t.TempDir()
			raw := buildTarBytes(t, tc.gz, tarEntries)
			staged, err := ioscap.StageInstallArchive(parent, tc.format, bytes.NewReader(raw), 1<<20)
			if err != nil {
				t.Fatalf("StageInstallArchive(%s) framework symlinks failed: %v", tc.format, err)
			}
			got, err := os.ReadFile(filepath.Join(staged.AppPath, "Frameworks", "Foo.framework", "Foo"))
			if err != nil || string(got) != "macho" {
				staged.Cleanup()
				t.Fatalf("framework symlink read = (%q, %v)", got, err)
			}
			staged.Cleanup()
		}

		ipaRaw := buildZipBytes(t, []struct {
			name string
			mode fs.FileMode
			body []byte
		}{
			{name: "Payload/", mode: fs.ModeDir | 0o755},
			{name: "Payload/MyApp.app/", mode: fs.ModeDir | 0o755},
			{name: "Payload/MyApp.app/Info.plist", mode: 0o644, body: []byte("<plist/>")},
			{name: "Payload/MyApp.app/Frameworks/Foo.framework/Versions/A/Foo", mode: 0o755, body: []byte("macho")},
			{name: "Payload/MyApp.app/Frameworks/Foo.framework/Versions/Current", mode: fs.ModeSymlink | 0o777, body: []byte("A")},
			{name: "Payload/MyApp.app/Frameworks/Foo.framework/Foo", mode: fs.ModeSymlink | 0o777, body: []byte("Versions/Current/Foo")},
		})
		parent := t.TempDir()
		stagedIPA, err := ioscap.StageInstallArchive(parent, ioscap.ArchiveFormatIPA, bytes.NewReader(ipaRaw), 1<<20)
		if err != nil {
			t.Fatalf("StageInstallArchive(ipa) framework symlinks failed: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(stagedIPA.AppPath, "Frameworks", "Foo.framework", "Foo"))
		if err != nil || string(got) != "macho" {
			stagedIPA.Cleanup()
			t.Fatalf("IPA framework symlink read = (%q, %v)", got, err)
		}
		stagedIPA.Cleanup()
	})
}
