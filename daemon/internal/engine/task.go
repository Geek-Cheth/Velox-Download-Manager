package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	var nr *errNonRetryable
	if errors.As(err, &nr) {
		return true
	}
	var pe *os.PathError
	return errors.As(err, &pe)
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

// openPartLocked reserves the name by creating the part itself. A pair of Stat
// checks alone lets concurrent downloads open and truncate the same file.
func (t *DownloadTask) openPartLocked() (*os.File, error) {
	if t.TempPath != "" && t.TargetPath != "" {
		f, err := os.OpenFile(t.TempPath, os.O_RDWR, 0)
		if !errors.Is(err, os.ErrNotExist) {
			return f, err
		}
	}
	filename := t.Filename
	ext := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	if base == "" {
		base = "download"
	}

	for i := 0; i < 10000; i++ {
		candidateName := filename
		if i > 0 {
			candidateName = fmt.Sprintf("%s (%d)%s", base, i, ext)
		}
		tp := filepath.Join(t.SaveDir, candidateName)
		tmp := tp + ".dlmpart"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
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
		if removeErr := os.Remove(tmp); removeErr != nil {
			return nil, removeErr
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, errors.New("could not reserve a unique download filename")
}

// Never replace a file created by someone else while the download was active.
func publishPart(tempPath, targetPath string) error {
	if err := os.Link(tempPath, targetPath); err == nil {
		return os.Remove(tempPath)
	} else if errors.Is(err, os.ErrExist) {
		return err
	}
	// Filesystems without hard links (e.g. exFAT): reserve the destination
	// exclusively before replacing the empty reservation with our part.
	reservation, err := os.OpenFile(targetPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	if err = reservation.Close(); err == nil {
		err = os.Rename(tempPath, targetPath)
	}
	if err != nil {
		_ = os.Remove(targetPath)
	}
	return err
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

	for {
		outcome = m.runSingleAttempt(task, ctx)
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
				task.Status = StatusError
				if !nonRetryable && task.RetryCount >= maxRetries {
					task.Error = fmt.Sprintf("Auto-resume failed after %d attempts: %v", task.RetryCount, outcome.err)
				} else if outcome.err != nil {
					task.Error = outcome.err.Error()
				}
				if outcome.err != nil {
					task.LastError = outcome.err.Error()
				}
				task.NextRetryAt = nil
				task.Speed = 0
				task.ETA = 0
				task.UpdatedAt = time.Now()
				task.mu.Unlock()
				return
			}

			attemptNum := task.RetryCount + 1
			task.RetryCount = attemptNum
			delay := m.retryDelayForAttempt(attemptNum)
			nextAt := time.Now().Add(delay)
			wakeCh := make(chan struct{})
			task.retryWakeCh = wakeCh
			task.Status = StatusRetrying
			if outcome.err != nil {
				task.LastError = outcome.err.Error()
			}
			task.NextRetryAt = &nextAt
			task.Speed = 0
			task.ETA = 0
			task.Error = formatRetryStatusMessage(attemptNum, maxRetries, delay, task.LastError)
			task.UpdatedAt = time.Now()
			task.mu.Unlock()

			m.saveState()
			m.notifyUpdate()

			timer := time.NewTimer(delay)
			wokeEarly := false
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				task.mu.Lock()
				if task.retryWakeCh == wakeCh {
					close(wakeCh)
					task.retryWakeCh = nil
				}
				task.NextRetryAt = nil
				task.mu.Unlock()
				m.markStoppedByUser(task)
				return

			case <-wakeCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				wokeEarly = true

			case <-timer.C:
			}

			task.mu.Lock()
			if task.retryWakeCh == wakeCh {
				close(wakeCh)
				task.retryWakeCh = nil
			}
			task.NextRetryAt = nil
			if wokeEarly {
				task.Error = ""
			}
			task.UpdatedAt = time.Now()
			task.mu.Unlock()
		}
	}
}

func (m *Manager) runSingleAttempt(task *DownloadTask, ctx context.Context) attemptOutcome {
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
	connections := task.Connections
	if connections < 1 {
		connections = 8
	}
	task.mu.Unlock()

	m.notifyUpdate()

	var probeErr error
	if !refreshed {
		probeRes, probeErr = probeURL(ctx, taskURL, headers, knownFilename, knownSize > 0 || attemptStartBytes > 0, 0)
	}
	if ctx.Err() != nil {
		m.markStoppedByUser(task)
		return attemptOutcome{kind: attemptStoppedByUser}
	}
	if probeErr != nil {
		var exp *errLinkExpired
		if errors.As(probeErr, &exp) {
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
		return attemptOutcome{kind: attemptError, err: &errNonRetryable{err: err}}
	}
	partFile, err := task.openPartLocked()
	if err != nil {
		task.mu.Unlock()
		return attemptOutcome{kind: attemptError, err: &errNonRetryable{err: err}}
	}

	targetPath := task.TargetPath
	tempPath := task.TempPath
	totalSize := task.TotalSize
	supportsRange := task.SupportsRange
	finalFilename := task.Filename

	fi, err := partFile.Stat()
	if err != nil {
		partFile.Close()
		task.mu.Unlock()
		return attemptOutcome{kind: attemptError, err: &errNonRetryable{err: err}}
	}
	saved, valid := task.savedBytesLocked(fi.Size())
	if !supportsRange || !isResume || !valid {
		task.Segments = buildSegments(totalSize, supportsRange, connections)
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

	// Snapshot which segments still need work.
	type segJob struct {
		seg   *Segment
		start int64
		end   int64
	}
	var jobs []segJob
	for _, seg := range task.Segments {
		if totalSize == 0 || (seg.EndByte >= 0 && seg.CurrentByte > seg.EndByte) {
			seg.Status = SegmentCompleted
			seg.Error = ""
			continue
		}
		seg.Status, seg.Error = SegmentPending, ""
		jobs = append(jobs, segJob{
			seg:   seg,
			start: seg.CurrentByte,
			end:   seg.EndByte,
		})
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

	segCtx, segCancel := context.WithCancel(ctx)
	defer segCancel()

	var (
		wg         sync.WaitGroup
		errMu      sync.Mutex
		firstErr   error
		expiredErr *errLinkExpired
	)

	for _, job := range jobs {
		wg.Add(1)
		go func(j segJob) {
			defer wg.Done()
			err := downloadSegment(
				segCtx,
				taskURL,
				headers,
				probeRes.ETag,
				supportsRange,
				totalSize,
				finalFilename,
				j.start,
				j.end,
				partFile,
				limiter,
				m.bodyReadTimeout,
				func(n int64) {
					task.mu.Lock()
					j.seg.CurrentByte += n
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
					j.seg.Status = status
					j.seg.Error = errMsg
					task.UpdatedAt = time.Now()
					task.mu.Unlock()
				},
			)
			if err != nil && !errors.Is(err, context.Canceled) {
				errMu.Lock()
				var exp *errLinkExpired
				if errors.As(err, &exp) {
					if expiredErr == nil {
						expiredErr = exp
					}
					segCancel()
				} else if firstErr == nil {
					firstErr = err
					segCancel()
				}
				errMu.Unlock()
			}
		}(job)
	}

	wg.Wait()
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
		if err := publishPart(tempPath, targetPath); err != nil {
			return attemptOutcome{
				kind: attemptError,
				err:  &errNonRetryable{err: fmt.Errorf("failed to finalize file: %w", err)},
			}
		}
		now := time.Now()
		task.Status = StatusCompleted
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
