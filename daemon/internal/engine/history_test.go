package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestClearFinishedPreservesFilesAndNotifiesOnce(t *testing.T) {
	m := newTestManager(t)
	id, events := m.Subscribe()
	defer m.Unsubscribe(id)
	dir := m.GetSettings().DownloadDir
	file, partial := filepath.Join(dir, "done"), filepath.Join(dir, "stopped.dlmpart")
	for _, name := range []string{file, partial} {
		if err := os.WriteFile(name, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m.mu.Lock()
	m.tasks = map[string]*DownloadTask{
		"a": {ID: "a", Status: StatusPaused},
		"b": {ID: "b", Status: StatusCompleted, TargetPath: file},
		"c": {ID: "c", Status: StatusCanceled, TempPath: partial},
		"d": {ID: "d", Status: StatusError},
	}
	m.order = []string{"a", "b", "c", "d"}
	m.awaitRefresh = AwaitRefreshState{Active: true, TaskID: "c"}
	m.mu.Unlock()
	if m.ClearFinished() != 2 || m.ClearFinished() != 0 {
		t.Fatal("expected exactly two entries to be removed and the next call to be a no-op")
	}
	if len(events) != 2 || (<-events).Type != "await_refresh" || (<-events).Type != "state" {
		t.Fatal("expected one refresh cancellation and one final snapshot")
	}
	snap := m.Snapshot()
	if snap.AwaitRefresh.Active || len(snap.Downloads) != 2 || snap.Downloads[0].ID != "d" || snap.Downloads[1].ID != "a" {
		t.Fatalf("unexpected history: %+v", snap)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("canceled partial file still present: %v", err)
	}
}

func TestSummaryMatchesSnapshot(t *testing.T) {
	m := &Manager{tasks: make(map[string]*DownloadTask)}
	for i, status := range []DownloadStatus{StatusPaused, StatusProbing, StatusDownloading, StatusRetrying, StatusCompleted} {
		id := fmt.Sprint(i)
		m.order = append(m.order, id)
		m.tasks[id] = &DownloadTask{ID: id, Status: status, Speed: int64(i + 1)}
	}
	got, want := m.Summary(), m.Snapshot()
	if got.Downloads != nil || got.ActiveCount != want.ActiveCount || got.GlobalSpeed != want.GlobalSpeed {
		t.Fatalf("summary=%+v snapshot=%+v", got, want)
	}
}

func BenchmarkHistoryStatus(b *testing.B) {
	m := &Manager{tasks: make(map[string]*DownloadTask)}
	for i := 0; i < 1000; i++ {
		id := fmt.Sprint(i)
		m.order = append(m.order, id)
		m.tasks[id] = &DownloadTask{ID: id, Status: StatusCompleted, Segments: buildSegments(8<<20, true, 8)}
	}
	for name, read := range map[string]func() StateSnapshot{"snapshot": m.Snapshot, "summary": m.Summary} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				read()
			}
		})
	}
}
