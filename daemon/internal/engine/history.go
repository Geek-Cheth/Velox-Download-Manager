package engine

import "os"

// Summary is the lightweight status needed before a browser handoff. It does
// not copy task URLs, request headers or segment lists from the user's history.
func (m *Manager) Summary() StateSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	summary := StateSnapshot{Settings: m.settings, AwaitRefresh: m.awaitRefresh}
	for _, task := range m.tasks {
		task.mu.Lock()
		switch task.Status {
		case StatusDownloading, StatusProbing, StatusRetrying:
			summary.ActiveCount++
			summary.GlobalSpeed += task.Speed
		}
		task.mu.Unlock()
	}
	return summary
}

// ClearFinished rechecks status under lock so a canceled download restarted
// during a clear isn't deleted based on an obsolete snapshot. Save and notify
// once for the whole batch, keeping the relative order of the remaining tasks.
func (m *Manager) ClearFinished() int {
	m.mu.Lock()
	kept := m.order[:0]
	var partials []string
	for _, id := range m.order {
		task := m.tasks[id]
		task.mu.Lock()
		if task.Status != StatusCompleted && (task.Status != StatusCanceled || task.running) {
			kept = append(kept, id)
			task.mu.Unlock()
			continue
		}
		if task.Status == StatusCanceled && task.TempPath != "" {
			partials = append(partials, task.TempPath)
		}
		delete(m.tasks, id)
		task.mu.Unlock()
		if m.awaitRefresh.Active && m.awaitRefresh.TaskID == id {
			m.awaitRefresh = AwaitRefreshState{}
			m.broadcast(Event{Type: "await_refresh", Data: m.awaitRefresh})
		}
	}
	removed := len(m.order) - len(kept)
	clear(m.order[len(kept):])
	m.order = kept
	m.mu.Unlock()

	for _, path := range partials {
		_ = os.Remove(path)
	}
	if removed != 0 {
		m.saveState()
		m.notifyUpdate()
	}
	return removed
}
