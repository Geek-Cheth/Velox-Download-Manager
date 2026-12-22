package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	minSegmentSplitSize = 64 * 1024 // 64 KB minimum before splitting across connections
	defaultMaxRetries   = 10
)

var retryBackoffSchedule = []time.Duration{
	3 * time.Second,
	6 * time.Second,
	12 * time.Second,
	25 * time.Second,
	45 * time.Second,
	60 * time.Second,
}

type errNonRetryable struct {
	err error
}

func (e *errNonRetryable) Error() string {
	return e.err.Error()
}

func (e *errNonRetryable) Unwrap() error {
	return e.err
}

type attemptKind int

const (
	attemptCompleted attemptKind = iota
	attemptStoppedByUser
	attemptExpired
	attemptError
)

type attemptOutcome struct {
	kind       attemptKind
	statusCode int
	err        error
}

func isNonRetryableAttemptError(err error) bool {
	if err == nil {
		return false
	}
	if isDiskFullError(err) || errors.Is(err, os.ErrPermission) {
		return true
	}
	if isTransientSharingError(err) {
		return false
	}
	var nr *errNonRetryable
	if errors.As(err, &nr) {
		return true
	}
	var pe *os.PathError
	var le *os.LinkError
	return errors.As(err, &pe) || errors.As(err, &le)
}

func formatRetryStatusMessage(attempt, maxRetries int, remaining time.Duration, causeText string) string {
	secs := int(math.Ceil(remaining.Seconds()))
	if secs < 0 {
		secs = 0
	}
	causeText = strings.TrimSpace(causeText)
	if len(causeText) > 140 {
		causeText = causeText[:137] + "..."
	}
	if causeText != "" {
		return fmt.Sprintf("Connection lost (%s). Auto-resuming in %ds (attempt %d/%d)...", causeText, secs, attempt, maxRetries)
	}
	return fmt.Sprintf("Connection lost. Auto-resuming in %ds (attempt %d/%d)...", secs, attempt, maxRetries)
}

func (m *Manager) retryDelayForAttempt(attempt int) time.Duration {
	sched := m.retrySchedule
	if len(sched) == 0 {
		sched = retryBackoffSchedule
	}
	idx := attempt - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sched) {
		idx = len(sched) - 1
	}
	return sched[idx]
}

func (m *Manager) markStoppedByUser(task *DownloadTask) {
	task.mu.Lock()
	defer task.mu.Unlock()
	if task.Status == StatusRetrying {
		task.Error = ""
	}
	if task.stopReason != "" {
		task.Status = task.stopReason
	} else {
		task.Status = StatusPaused
	}
	for _, seg := range task.Segments {
		if seg.Status == SegmentDownloading {
			seg.Status = SegmentPaused
		}
	}
	task.NextRetryAt = nil
	task.Speed = 0
	task.ETA = 0
	task.UpdatedAt = time.Now()
}

func (t *DownloadTask) computeETALocked() int64 {
	if t.TotalSize <= 0 || t.TotalSize <= t.Downloaded {
		return 0
	}
	rate := t.etaSpeed
	if rate <= 0 && t.Speed > 0 {
		rate = float64(t.Speed)
	}
	if t.SpeedLimitKBPS > 0 {
		capBPS := float64(t.SpeedLimitKBPS) * 1024
		if rate > capBPS {
			rate = capBPS
		}
	}
	if rate <= 0 {
		return 0
	}
	eta := int64(math.Ceil(float64(t.TotalSize-t.Downloaded) / rate))
	if eta < 1 {
		eta = 1
	}
	return eta
}

func numberedFilename(filename string, n int) string {
	ext := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	if base == "" {
		base = "download"
	}
	return fmt.Sprintf("%s (%d)%s", base, n, ext)
}

var errNoUniqueName = &errNonRetryable{err: errors.New("could not reserve a unique download filename")}

// openPartLocked reserves the name by creating the part itself. A pair of Stat
// checks alone lets concurrent downloads open and truncate the same file.
func (t *DownloadTask) openPartLocked() (*os.File, error) {
	if t.TempPath != "" && t.TargetPath != "" {
		f, err := openWithRetry(t.TempPath, os.O_RDWR, 0)
		if !errors.Is(err, os.ErrNotExist) {
			return f, err
		}
	}
	for i := 0; i < 10000; i++ {
		candidateName := t.Filename
		if i > 0 {
			candidateName = numberedFilename(t.Filename, i)
		}
		tp := filepath.Join(t.SaveDir, candidateName)
		tmp := tp + ".dlmpart"
		f, err := openWithRetry(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// Check after claiming the part: a previous owner may just have
		// published its target and released the name.
		_, err = os.Lstat(tp)
		if errors.Is(err, os.ErrNotExist) {
			t.TargetPath, t.TempPath = tp, tmp
			t.Filename = candidateName
			t.Category = InferCategory(candidateName)
			return f, nil
		}
		f.Close()
		if removeErr := removeWithRetry(tmp); removeErr != nil {
			return nil, removeErr
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, errNoUniqueName
}

// A successful hard link commits the download. Cleanup can fail independently,
// or a previous attempt may have committed before the daemon stopped.
func publishPart(tempPath, targetPath string) error {
	err := retryFSLock(func() error { return os.Link(tempPath, targetPath) })
	if errors.Is(err, os.ErrExist) {
		target, targetErr := os.Lstat(targetPath)
		part, partErr := os.Lstat(tempPath)
		if targetErr != nil || partErr != nil || !os.SameFile(target, part) {
			return os.ErrExist
		}
	} else if err != nil {
		if isTransientSharingError(err) || isDiskFullError(err) {
			return err
		}
		// Filesystems such as exFAT do not support hard links.
		return renameExclusive(tempPath, targetPath)
	}
	removeBestEffort(tempPath)
	return nil
}

// The original part stays in place while we search. Another download's part
// reserves its matching target, even when that target does not yet exist.
func (t *DownloadTask) finalizeLocked() error {
	if err := publishPart(t.TempPath, t.TargetPath); !errors.Is(err, os.ErrExist) {
		return err
	}
	name := SanitizeFilename(t.OriginalFilename)
	if name == "" {
		name = t.Filename
	}
nextName:
	for i := 1; i < 10000; i++ {
		candidate := numberedFilename(name, i)
		target := filepath.Join(t.SaveDir, candidate)
		for _, path := range []string{target, target + ".dlmpart"} {
			if _, err := os.Lstat(path); err == nil {
				continue nextName
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		// publishPart claims the target exclusively, including if another
		// process races us between checking the part and publishing.
		if err := publishPart(t.TempPath, target); errors.Is(err, os.ErrExist) {
			continue
		} else if err != nil {
			return err
		}
		t.TargetPath = target
		t.Filename = candidate
		t.Category = InferCategory(candidate)
		return nil
	}
	return errNoUniqueName
}

// Validate the entire saved layout before preallocation can hide missing data.
// Offsets, not cached counters or statuses, are the source of truth.
func (t *DownloadTask) savedBytesLocked(partSize int64) (int64, bool) {
	var next, saved int64
	for _, seg := range t.Segments {
		if seg.StartByte != next || seg.CurrentByte < next || (seg.CurrentByte > next && seg.CurrentByte > partSize) {
			return 0, false
		}
		if t.TotalSize < 0 {
			return seg.CurrentByte, len(t.Segments) == 1 && seg.EndByte == -1
		}
		if seg.EndByte < next || seg.EndByte >= t.TotalSize || seg.CurrentByte > seg.EndByte+1 {
			return 0, false
		}
		saved += seg.CurrentByte - next
		next = seg.EndByte + 1
	}
	return saved, next == t.TotalSize
}

func buildSegments(totalSize int64, supportsRange bool, connections int) []*Segment {
	if !supportsRange || totalSize <= minSegmentSplitSize || connections <= 1 {
		end := int64(-1)
		if totalSize > 0 {
			end = totalSize - 1
		}
		return []*Segment{
			{
				ID:          0,
				StartByte:   0,
				CurrentByte: 0,
				EndByte:     end,
				Status:      SegmentPending,
			},
		}
	}

	n := connections
	if n > 16 {
		n = 16
	}
	if int64(n) > totalSize/minSegmentSplitSize {
		n = int(totalSize / minSegmentSplitSize)
		if n < 1 {
			n = 1
		}
	}

	segments := make([]*Segment, n)
	chunkSize := totalSize / int64(n)
	var offset int64
	for i := 0; i < n; i++ {
		start := offset
		end := start + chunkSize - 1
		if i == n-1 {
			end = totalSize - 1
		}
		segments[i] = &Segment{
			ID:          i,
			StartByte:   start,
			CurrentByte: start,
			EndByte:     end,
			Status:      SegmentPending,
		}
		offset = end + 1
	}
	return segments
}

// runTask executes the probe -> preallocate -> segmented download -> finalize lifecycle,
// automatically retrying transient connection failures with progressive backoff until
// completion, user intervention, retry exhaustion, or link expiration.
func (m *Manager) runTask(task *DownloadTask, ctx context.Context, cancel context.CancelFunc, doneCh chan struct{}) {
	var outcome attemptOutcome
	var finalError string
	defer func() {
		cancel()
		task.mu.Lock()
		// Publish expiry and release the worker together. Once callers can
		// see link_expired, an immediate Retry must not be ignored.
		if outcome.kind == attemptExpired {
			task.Status = StatusLinkExpired
			task.StatusCode = outcome.statusCode
			if outcome.err != nil {
				task.Error = outcome.err.Error()
				task.LastError = task.Error
			}
			task.Speed, task.ETA = 0, 0
			task.UpdatedAt = time.Now()
		}
		if finalError != "" {
			task.Status = StatusError
			task.Error = finalError
			task.LastError = outcome.err.Error()
			task.Speed, task.ETA = 0, 0
			task.UpdatedAt = time.Now()
		}
		if task.stopReason != "" && task.Status != StatusCompleted {
			task.Status = task.stopReason
			task.Error = ""
		}
		task.running = false
		task.runCancel = nil
		task.stopReason = ""
		task.doneCh = nil
		task.NextRetryAt = nil
		if task.retryWakeCh != nil {
			close(task.retryWakeCh)
			task.retryWakeCh = nil
		}
		task.mu.Unlock()
		close(doneCh)
		m.onTaskFinished(task)
		if outcome.kind == attemptExpired {
			if snapshot := task.Clone(); snapshot.Status == StatusLinkExpired {
				m.broadcast(Event{Type: "link_expired", Data: snapshot})
			}
		}
	}()

	var recovery recoveryState
	for {
		outcome = m.runAttempt(task, ctx, &recovery)
		switch outcome.kind {
		case attemptCompleted, attemptStoppedByUser, attemptExpired:
			return

		case attemptError:
			if ctx.Err() != nil {
				m.markStoppedByUser(task)
				return
			}

			task.mu.Lock()
			maxRetries := task.MaxRetries
			if maxRetries <= 0 {
				maxRetries = defaultMaxRetries
				task.MaxRetries = maxRetries
			}
			nonRetryable := isNonRetryableAttemptError(outcome.err)
			if nonRetryable || task.RetryCount >= maxRetries {
				finalError = outcome.err.Error()
				if !nonRetryable {
					finalError = fmt.Sprintf("Auto-resume failed after %d attempts: %v", task.RetryCount, outcome.err)
				}
				task.mu.Unlock()
				return
			}

			task.RecoveryReason = ""
			task.RetryCount++
			task.LastError = outcome.err.Error()
			recovery.blockUntil(time.Now().Add(m.retryDelayForAttempt(task.RetryCount)))
			task.mu.Unlock()
			if err := m.waitRetry(ctx, task, &recovery, StatusProbing); err != nil {
				m.markStoppedByUser(task)
				return
			}
		}
	}
}

func (m *Manager) runSingleAttempt(task *DownloadTask, ctx context.Context) attemptOutcome {
	return m.runAttempt(task, ctx, &recoveryState{})
}

func (m *Manager) runAttempt(task *DownloadTask, ctx context.Context, recovery *recoveryState) attemptOutcome {
	if ctx.Err() != nil {
		m.markStoppedByUser(task)
		return attemptOutcome{kind: attemptStoppedByUser}
	}

	task.mu.Lock()
	task.Status = StatusProbing
	task.Error = ""
	task.StatusCode = 0
	task.Speed = 0
	task.ETA = 0
	task.NextRetryAt = nil
	task.UpdatedAt = time.Now()

	taskURL := task.URL
	headers := effectiveHeaders(task.Headers, task.secretHeaders)
	knownFilename := task.Filename
	knownSize := task.TotalSize
	attemptStartBytes := task.Downloaded
	existingSegCount := len(task.Segments)
	probeRes := task.pendingProbe
	task.pendingProbe = nil
	refreshed := probeRes != nil
	saveDir := task.SaveDir
	recovery.syncLimitLocked(task)
	task.mu.Unlock()

	m.notifyUpdate()

	var probeErr error
	for !refreshed && ctx.Err() == nil {
		task.mu.Lock()
		recovery.syncLimitLocked(task)
		task.mu.Unlock()
		job := segmentJob{id: -1, generation: recovery.generation}
		probeRes, probeErr = probeURL(ctx, taskURL, headers, knownFilename, knownSize > 0 || attemptStartBytes > 0, 0)
		var rejection *httpRejection
		if !errors.As(probeErr, &rejection) {
			break
		}
		if probeErr = m.recordRejection(task, recovery, job, 1, rejection); probeErr != nil {
			break
		}
		if probeErr = m.waitRetry(ctx, task, recovery, StatusProbing); probeErr != nil {
			break
		}
	}
	if ctx.Err() != nil {
		m.markStoppedByUser(task)
		return attemptOutcome{kind: attemptStoppedByUser}
	}
	if probeErr != nil {
		var exp *errLinkExpired
		if errors.As(probeErr, &exp) {
			recovery.logExpiry(task.ID, segmentJob{id: -1}, 1, exp)
			return attemptOutcome{
				kind:       attemptExpired,
				statusCode: exp.StatusCode,
				err:        exp,
			}
		}
		return attemptOutcome{
			kind: attemptError,
			err:  probeErr,
		}
	}

	task.mu.Lock()
	isResume := existingSegCount > 0 && task.TempPath != "" && (task.TotalSize > 0 || (refreshed && task.Downloaded > 0))
	if isResume {
		// Keep the recorded paths so a legacy name cannot orphan saved data.
		task.Filename = SanitizeFilename(task.Filename)
		task.Category = InferCategory(task.Filename)
		var resumeBytes int64
		if task.SupportsRange {
			resumeBytes = task.Downloaded
		}
		if err := probeRes.validateResume(task.TotalSize, resumeBytes, task.ETag); err != nil {
			task.StatusCode = probeRes.StatusCode
			task.mu.Unlock()
			return attemptOutcome{
				kind:       attemptError,
				statusCode: probeRes.StatusCode,
				err:        &errNonRetryable{err: err},
			}
		}
		task.SupportsRange = probeRes.SupportsRange
		task.StatusCode = probeRes.StatusCode
	} else {
		if task.Filename == "" || task.Filename == "download" || task.Filename == "download.bin" {
			task.Filename = probeRes.Filename
		}
		if task.Filename == "" {
			task.Filename = "download.bin"
		}
		task.Filename = SanitizeFilename(task.Filename)
		task.Category = InferCategory(task.Filename)
		if task.TargetPath == "" || task.TempPath == "" {
			task.OriginalFilename = task.Filename
		}
		task.TotalSize = probeRes.TotalSize
		task.SupportsRange = probeRes.SupportsRange
		task.StatusCode = probeRes.StatusCode
	}

	task.ExpectedURL, _ = normalizedOrigin(probeRes.FinalURL)
	task.ETag = probeRes.ETag

	if err := os.MkdirAll(saveDir, 0755); err != nil {
		task.mu.Unlock()
		return attemptOutcome{kind: attemptError, err: err}
	}
	partFile, err := task.openPartLocked()
	if err != nil {
		task.mu.Unlock()
		return attemptOutcome{kind: attemptError, err: err}
	}

	totalSize := task.TotalSize
	supportsRange := task.SupportsRange
	finalFilename := task.Filename

	fi, err := partFile.Stat()
	if err != nil {
		partFile.Close()
		task.mu.Unlock()
		return attemptOutcome{kind: attemptError, err: err}
	}
	saved, valid := task.savedBytesLocked(fi.Size())
	if !supportsRange || !isResume || !valid {
		task.Segments = buildSegments(totalSize, supportsRange, task.Connections)
		saved = 0
	}
	task.Downloaded = saved
	// For an open-ended stream, discard any bytes beyond the last checkpoint.
	if size := max(totalSize, saved); fi.Size() != size {
		if err := partFile.Truncate(size); err != nil {
			partFile.Close()
			task.mu.Unlock()
			return attemptOutcome{kind: attemptError, err: &errNonRetryable{err: fmt.Errorf("failed to size temp file: %w", err)}}
		}
	}

	var pending []int
	for i, seg := range task.Segments {
		seg.Error = ""
		if totalSize == 0 || (seg.EndByte >= 0 && seg.CurrentByte > seg.EndByte) {
			seg.Status = SegmentCompleted
			continue
		}
		seg.Status = SegmentPending
		pending = append(pending, i)
	}

	if task.limiter == nil {
		task.limiter = newRateLimiter(task.SpeedLimitKBPS)
	} else {
		task.limiter.SetLimitKBPS(task.SpeedLimitKBPS)
	}
	limiter := task.limiter

	now := time.Now()
	task.Status = StatusDownloading
	task.lastSpeedAt = now
	task.lastBytes = task.Downloaded
	task.runStartAt = now
	task.runStartBytes = task.Downloaded
	task.etaSpeed = 0
	task.UpdatedAt = now
	task.mu.Unlock()

	m.saveState()
	m.notifyUpdate()

	transfer := func(segCtx context.Context, seg *Segment, job segmentJob) error {
		return downloadSegment(
			segCtx,
			taskURL,
			headers,
			probeRes.ETag,
			supportsRange,
			totalSize,
			finalFilename,
			job.start,
			job.end,
			partFile,
			limiter,
			m.bodyReadTimeout,
			func(n int64) {
				task.mu.Lock()
				seg.CurrentByte += n
				task.Downloaded += n
				// Replaying a prefix on every restart isn't resumable progress.
				if supportsRange && totalSize > 0 && task.Downloaded > attemptStartBytes && (task.RetryCount > 0 || task.LastError != "") {
					task.RetryCount = 0
					task.LastError = ""
				}
				task.UpdatedAt = time.Now()
				task.mu.Unlock()
			},
			func(status SegmentStatus, errMsg string) {
				task.mu.Lock()
				seg.Status = status
				seg.Error = errMsg
				task.UpdatedAt = time.Now()
				task.mu.Unlock()
			},
		)
	}
	firstErr := m.runSegments(ctx, task, pending, recovery, transfer, func() error {
		return verifyResumeProbe(ctx, task, headers, partFile)
	})
	var expiredErr *errLinkExpired
	errors.As(firstErr, &expiredErr)
	fileErr := errors.Join(partFile.Sync(), partFile.Close())

	task.mu.Lock()
	defer task.mu.Unlock()

	task.Speed = 0
	task.ETA = 0
	task.UpdatedAt = time.Now()

	allDone := len(task.Segments) > 0
	for _, seg := range task.Segments {
		if seg.Status != SegmentCompleted {
			allDone = false
			break
		}
	}

	switch {
	case fileErr != nil:
		// Do not trust offsets for data the filesystem failed to commit.
		task.Downloaded = 0
		task.Segments = nil
		return attemptOutcome{kind: attemptError, err: &errNonRetryable{err: fmt.Errorf("failed to save temp file: %w", fileErr)}}

	case allDone && expiredErr == nil && firstErr == nil && ctx.Err() == nil:
		if task.TotalSize < 0 || (task.TotalSize == 0 && task.Downloaded > 0) {
			task.TotalSize = task.Downloaded
		}
		if err := task.finalizeLocked(); err != nil {
			return attemptOutcome{
				kind: attemptError,
				err:  fmt.Errorf("failed to finalize file: %w", err),
			}
		}
		now := time.Now()
		task.Status = StatusCompleted
		task.StatusCode = probeRes.StatusCode
		task.CompletedAt = &now
		task.Error = ""
		task.LastError = ""
		task.RetryCount = 0
		task.NextRetryAt = nil
		return attemptOutcome{kind: attemptCompleted}

	case expiredErr != nil:
		for _, seg := range task.Segments {
			if seg.Status == SegmentDownloading {
				seg.Status = SegmentPaused
			}
		}
		return attemptOutcome{
			kind:       attemptExpired,
			statusCode: expiredErr.StatusCode,
			err:        expiredErr,
		}

	case ctx.Err() != nil:
		if task.stopReason != "" {
			task.Status = task.stopReason
		} else {
			task.Status = StatusPaused
		}
		task.NextRetryAt = nil
		for _, seg := range task.Segments {
			if seg.Status == SegmentDownloading {
				seg.Status = SegmentPaused
			}
		}
		return attemptOutcome{kind: attemptStoppedByUser}

	case firstErr != nil:
		for _, seg := range task.Segments {
			if seg.Status == SegmentDownloading {
				seg.Status = SegmentPaused
			}
		}
		return attemptOutcome{
			kind: attemptError,
			err:  firstErr,
		}

	default:
		task.Status = StatusPaused
		task.NextRetryAt = nil
		return attemptOutcome{kind: attemptStoppedByUser}
	}
}

// runSegments owns the pending queue and all in-flight jobs. A segment can
// only reenter the queue after its previous worker has returned.
func (m *Manager) runSegments(ctx context.Context, t *DownloadTask, pending []int, s *recoveryState,
	transfer func(context.Context, *Segment, segmentJob) error, verify func() error) error {
	type result struct {
		index int
		err   error
	}
	segCtx, cancel := context.WithCancel(ctx)
	results := make(chan result, 16)
	inFlight := make(map[int]segmentJob)
	segFailures := make(map[int]int)
	defer func() {
		cancel()
		for len(inFlight) > 0 {
			delete(inFlight, (<-results).index)
		}
		t.mu.Lock()
		t.ActiveConnections = 0
		t.mu.Unlock()
	}()

	var stopErr error
	for len(pending) > 0 || len(inFlight) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(inFlight) == 0 {
			if stopErr != nil {
				return stopErr
			}
			if s.verifyNeeded {
				s.blockUntil(time.Now().Add(m.ambiguous403Cooldown))
			}
			if err := m.waitRetry(ctx, t, s, StatusDownloading); err != nil {
				return err
			}
			if s.verifyNeeded {
				t.mu.Lock()
				s.syncLimitLocked(t)
				offset, _ := t.verificationOffsetLocked()
				t.ActiveConnections = 1
				t.mu.Unlock()
				err := verify()
				t.mu.Lock()
				t.ActiveConnections = 0
				t.mu.Unlock()
				var rejection *httpRejection
				var expired *errLinkExpired
				job := segmentJob{id: -1, start: offset, end: offset, generation: s.generation}
				if errors.As(err, &expired) {
					s.logExpiry(t.ID, job, 1, expired)
					return err
				}
				if errors.As(err, &rejection) {
					if err := m.recordRejection(t, s, job, 1, rejection); err != nil {
						return err
					}
					continue
				}
				if err != nil {
					return err
				}
				s.verifyNeeded, s.verified = false, true
			}
		}

		t.mu.Lock()
		s.syncLimitLocked(t)
		canStart := stopErr == nil && !s.verifyNeeded
		if canStart && !time.Now().Before(s.blockedUntil) {
			for len(pending) > 0 && len(inFlight) < s.limit {
				index := pending[0]
				pending = pending[1:]
				seg := t.Segments[index]
				job := segmentJob{id: seg.ID, start: seg.CurrentByte, end: seg.EndByte, generation: s.generation}
				inFlight[index] = job
				t.ActiveConnections = len(inFlight)
				go func() {
					results <- result{index, transfer(segCtx, seg, job)}
				}()
			}
		}
		t.mu.Unlock()

		// A cooldown can end while an earlier worker is still streaming.
		var timer *time.Timer
		var ready <-chan time.Time
		if canStart && len(pending) > 0 && len(inFlight) < s.limit {
			timer = time.NewTimer(time.Until(s.blockedUntil))
			ready = timer.C
		}
		var res result
		select {
		case res = <-results:
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return ctx.Err()
		case <-t.connWakeCh:
			if timer != nil {
				timer.Stop()
			}
			continue
		case <-ready:
			continue
		}
		if timer != nil {
			timer.Stop()
		}
		job := inFlight[res.index]
		active := len(inFlight)
		// Account for every consumed result before cancellation can return
		// control to the deferred drain. Each worker sends only once.
		delete(inFlight, res.index)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		t.mu.Lock()
		t.ActiveConnections = len(inFlight)
		resumable := t.SupportsRange && t.TotalSize > 0
		t.mu.Unlock()
		if res.err == nil {
			continue
		}
		var rejection *httpRejection
		var expired *errLinkExpired
		switch {
		case errors.As(res.err, &expired):
			s.logExpiry(t.ID, job, active, expired)
			return res.err
		case isNonRetryableAttemptError(res.err):
			return res.err
		case errors.As(res.err, &rejection):
			err := m.recordRejection(t, s, job, active, rejection)
			if errors.As(err, &expired) {
				return err
			}
			if stopErr == nil {
				stopErr = err
			}
		default:
			// Preserve ordinary whole-attempt recovery, including a fresh
			// metadata probe. During throttling, avoid restarting siblings.
			segFailures[res.index]++
			if stopErr == nil && (!resumable || s.restrictionRounds == 0 || segFailures[res.index] > 2) {
				return res.err
			}
			s.blockUntil(time.Now().Add(m.retryDelayForAttempt(segFailures[res.index])))
		}
		t.mu.Lock()
		seg := t.Segments[res.index]
		seg.Status, seg.Error = SegmentPending, ""
		t.mu.Unlock()
		pending = append(pending, res.index)
	}
	return stopErr
}
