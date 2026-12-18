package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

func TestWindowsSafeFilenames(t *testing.T) {
	for input, want := range map[string]string{
		"CON": "_CON", "con.zip": "_con.zip", "NUL": "_NUL",
		"aux.tar.gz": "_aux.tar.gz", "PRN .pdf": "_PRN .pdf",
		"COM1.txt": "_COM1.txt", "LPT9": "_LPT9", " .lPt2. ": "_lPt2",
		"a\r\nb.zip": "ab.zip", "a\x00b\x1fc\x7f": "abc", "\x00": "download",
		"\x1f": "download", "\x7f": "download", "COM10.txt": "COM10.txt",
		"conifer.txt": "conifer.txt", "photo 01.jpg": "photo 01.jpg",
		`C:\tmp\nul.tar.gz`: "_nul.tar.gz", "a:b?.zip": "a_b_.zip",
	} {
		if got := SanitizeFilename(input); got != want {
			t.Errorf("SanitizeFilename(%q) = %q, want %q", input, got, want)
		}
	}
	for _, input := range []string{
		strings.Repeat("a", 320) + ".zip",
		strings.Repeat("😀", 310) + ".zip",
		strings.Repeat("界", 100) + ".zip",
		"CON." + strings.Repeat("界", 301) + ".zip",
		strings.Repeat("b", 195) + " ." + strings.Repeat("x", 200) + ".zip",
	} {
		got := SanitizeFilename(input)
		if n := len(utf16.Encode([]rune(got))); n > 200 || len(got) > 200 || !utf8.ValidString(got) ||
			!strings.HasSuffix(got, ".zip") || SanitizeFilename(got) != got {
			t.Errorf("unsafe filename (%d utf16, %d bytes): %q", n, len(got), got)
		}
	}
}

func TestFilenameFromURLDecodesOnce(t *testing.T) {
	for input, want := range map[string]string{
		"file%20name.zip":   "file name.zip",
		"file%2520name.zip": "file%20name.zip",
		"file%252Fname.zip": "file%2Fname.zip",
		"one+two.txt":       "one+two.txt",
	} {
		if got := filenameFromURL("https://example.org/files/" + input + "?q=test"); got != want {
			t.Errorf("filenameFromURL(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestPublishPartWindowsCompat(t *testing.T) {
	for _, mode := range []string{"new", "already linked", "different file", "rename fallback", "failed rename"} {
		t.Run(mode, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "file.zip")
			part := target + ".dlmpart"
			if mode == "failed rename" {
				if err := renameExclusive(part, target); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing part: %v", err)
				}
				if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("reservation left behind: %v", err)
				}
				return
			}
			if err := os.WriteFile(part, []byte("download"), 0600); err != nil {
				t.Fatal(err)
			}
			publish := publishPart
			switch mode {
			case "already linked":
				if err := os.Link(part, target); err != nil {
					t.Skipf("hard links unavailable: %v", err)
				}
			case "different file":
				if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := publish(part, target); !errors.Is(err, os.ErrExist) {
					t.Fatalf("collision: %v", err)
				}
				assertFileContents(t, target, "original")
				assertFileContents(t, part, "download")
				return
			case "rename fallback":
				publish = renameExclusive
			}
			if err := publish(part, target); err != nil {
				t.Fatal(err)
			}
			assertFileContents(t, target, "download")
			if _, err := os.Lstat(part); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("part left behind: %v", err)
			}
		})
	}
}

func assertFileContents(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("read %q: got %q, want %q, err=%v", path, got, want, err)
	}
}

func TestFinalizeFindsNextFreeFilename(t *testing.T) {
	for _, n := range []int{1, 3} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			m := newTestManager(t)
			dir := m.GetSettings().DownloadDir
			target := filepath.Join(dir, "file.zip")
			occupied := []string{target}
			if n == 3 {
				occupied = append(occupied, filepath.Join(dir, "file (1).zip.dlmpart"), filepath.Join(dir, "file (2).zip"))
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=0-0" {
					for _, path := range occupied {
						if err := os.WriteFile(path, []byte("unrelated"), 0600); err != nil {
							t.Error(err)
						}
					}
				}
				serveRangePayload(w, r, []byte("download"), "file.zip")
			}))
			defer srv.Close()
			task := &DownloadTask{URL: srv.URL, SaveDir: dir}
			out := m.runSingleAttempt(task, context.Background())
			want := fmt.Sprintf("file (%d).zip", n)
			if out.kind != attemptCompleted || task.Status != StatusCompleted || task.Filename != want ||
				task.TargetPath != filepath.Join(dir, want) || task.Category != "compressed" {
				t.Fatalf("outcome=%+v task=%+v", out, task)
			}
			for _, path := range occupied {
				assertFileContents(t, path, "unrelated")
			}
			assertFileContents(t, task.TargetPath, "download")
		})
	}
}

func TestTimestampedCorruptStateBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	legacy := path + ".corrupt"
	if err := os.WriteFile(legacy, []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"{broken", "{again"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		m, err := NewManager(dir, dir)
		if err != nil {
			t.Fatal(err)
		}
		m.Shutdown()
	}
	assertFileContents(t, legacy, "legacy")
	backups, err := filepath.Glob(legacy + ".*")
	if err != nil || len(backups) != 2 {
		t.Fatalf("backups=%v err=%v", backups, err)
	}
	want := map[string]bool{"{broken": true, "{again": true}
	for _, backup := range backups {
		if _, err := strconv.ParseInt(strings.TrimPrefix(backup, legacy+"."), 10, 64); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(backup)
		if err != nil || !want[string(data)] {
			t.Fatalf("unexpected backup %q: %v", data, err)
		}
		delete(want, string(data))
	}
}

type failingPartWriter struct{ err error }

func (w failingPartWriter) WriteAt([]byte, int64) (int, error) { return 0, w.err }

func TestDiskFullStopsSegmentRetries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRangePayload(w, r, []byte("download"), "file.zip")
	}))
	defer srv.Close()
	codes := []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT}
	if runtime.GOOS == "windows" {
		codes = []syscall.Errno{112, 39}
	}
	for _, code := range codes {
		writeErr := &os.PathError{Op: "write", Path: "file.zip.dlmpart", Err: code}
		err := downloadSegment(context.Background(), srv.URL, nil, "", false, 8, "file.zip", 0, 7,
			failingPartWriter{writeErr}, nil, time.Second, func(int64) { t.Error("counted failed write") }, func(SegmentStatus, string) {})
		var nr *errNonRetryable
		if !errors.As(err, &nr) || !errors.Is(err, code) || !isDiskFullError(err) || !isNonRetryableAttemptError(err) {
			t.Errorf("disk full %v did not stop retries: %v", code, err)
		}
	}
}

func TestFileLockRetryPolicy(t *testing.T) {
	for _, code := range []syscall.Errno{5, 32, 33} {
		err := &os.PathError{Op: "open", Path: "file.zip", Err: code}
		windows := runtime.GOOS == "windows"
		if isTransientFSLockError(err) != windows || isNonRetryableAttemptError(err) != (!windows || code == 5) {
			t.Errorf("wrong lock policy for %v", err)
		}
	}
	for _, successAt := range []int{1, 3, 6} {
		calls := 0
		err := retryFileOp(5, 0, func() error {
			calls++
			if calls == successAt {
				return nil
			}
			return os.ErrPermission
		}, func(err error) bool { return errors.Is(err, os.ErrPermission) })
		if calls != min(successAt, 5) || (err != nil) != (successAt > 5) {
			t.Errorf("successAt=%d calls=%d err=%v", successAt, calls, err)
		}
	}
}

func TestAbsoluteDownloadPaths(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(t.TempDir(), "./old/../default")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	m.rootCancel() // Keep downloads queued, without opening files in the working directory.
	if got := m.GetSettings().DownloadDir; got != filepath.Join(cwd, "default") {
		t.Fatalf("default directory: %q", got)
	}
	settings, err := m.UpdateSettings(Settings{DownloadDir: " ./old/../updated "})
	if err != nil || settings.DownloadDir != filepath.Join(cwd, "updated") {
		t.Fatalf("updated directory: %q (%v)", settings.DownloadDir, err)
	}
	for input, want := range map[string]string{"": "updated", "./old/../custom": "custom"} {
		task, _, err := m.AddDownload(AddDownloadRequest{URL: "https://example.org/file.zip", SaveDir: input})
		if err != nil || task.SaveDir != filepath.Join(cwd, want) {
			t.Fatalf("save directory for %q: task=%+v err=%v", input, task, err)
		}
	}

	dir := t.TempDir()
	state := `{"settings":{"downloadDir":"legacy"},"downloads":[{"id":"saved","saveDir":"old","tempPath":"old/file.zip.dlmpart","targetPath":"old/file.zip"}]}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	restored, err := NewManager(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Shutdown)
	snap := restored.Snapshot()
	if snap.Settings.DownloadDir != filepath.Join(cwd, "legacy") || len(snap.Downloads) != 1 {
		t.Fatalf("restored state: %+v", snap)
	}
	task := snap.Downloads[0]
	if task.SaveDir != filepath.Join(cwd, "old") || task.TargetPath != filepath.Join(cwd, "old", "file.zip") ||
		task.TempPath != task.TargetPath+".dlmpart" {
		t.Fatalf("restored paths: %+v", task)
	}
}

func TestResumeSanitizesNameAndKeepsPaths(t *testing.T) {
	m := newTestManager(t)
	dir := m.GetSettings().DownloadDir
	target := filepath.Join(dir, "legacy.zip")
	task := &DownloadTask{
		URL: "https://example.org/file.zip", SaveDir: dir, Filename: "C\rON.zip",
		TargetPath: target, TempPath: target + ".dlmpart", TotalSize: 8, Downloaded: 8,
		SupportsRange: true, Segments: []*Segment{{EndByte: 7, CurrentByte: 8}},
		pendingProbe: &probeResult{TotalSize: 8, SupportsRange: true},
	}
	if err := os.WriteFile(task.TempPath, []byte("download"), 0600); err != nil {
		t.Fatal(err)
	}
	out := m.runSingleAttempt(task, context.Background())
	if out.kind != attemptCompleted || task.Filename != "_CON.zip" || task.TargetPath != target ||
		task.TempPath != target+".dlmpart" {
		t.Fatalf("outcome=%+v task=%+v", out, task)
	}
	assertFileContents(t, target, "download")
}
