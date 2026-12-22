package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type rejectionReason string

const (
	reasonUnknown          rejectionReason = "unknown"
	reasonConnectionLimit  rejectionReason = "connection_limit"
	reasonRateLimit        rejectionReason = "rate_limit"
	reasonAccessDenied     rejectionReason = "access_denied"
	reasonLinkExpired      rejectionReason = "link_expired"
	reasonHTMLResponse     rejectionReason = "html_response"
	reasonRangeUnsupported rejectionReason = "range_unsupported"
)

// Keep only safe, structured response details. The server can echo credentials
// or signed URLs anywhere in a free-form message.
type httpRejection struct {
	StatusCode        int
	Reason            rejectionReason
	ContentType       string
	ServerCode        string
	RetryAfter        time.Time
	RetryAfterSeconds int64
	RateLimit         int64
	RateRemaining     int64
}

func (r *httpRejection) Error() string {
	switch r.Reason {
	case reasonConnectionLimit:
		return fmt.Sprintf("The website limited simultaneous downloads (HTTP %d).", r.StatusCode)
	case reasonRateLimit:
		return fmt.Sprintf("The website limited the request rate (HTTP %d).", r.StatusCode)
	default:
		return fmt.Sprintf("The website rejected the request (HTTP %d).", r.StatusCode)
	}
}

func parseRetryAfter(value string, now time.Time) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value != "" && strings.Trim(value, "0123456789") == "" {
		// ParseUint saturates on overflow. Even an unrepresentably long
		// delay must stop automatic retries, not fall back to a short wait.
		seconds, _ := strconv.ParseUint(value, 10, 64)
		seconds = min(seconds, math.MaxInt64/uint64(time.Second))
		return now.Add(time.Duration(seconds) * time.Second), true
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return time.Time{}, false
	}
	if at.Before(now) {
		at = now
	}
	return at, true
}

func rateHeader(h http.Header, suffix string) int64 {
	for _, prefix := range []string{"X-Ratelimit-", "RateLimit-"} {
		if n, err := strconv.ParseUint(strings.TrimSpace(h.Get(prefix+suffix)), 10, 63); err == nil {
			return int64(n)
		}
	}
	return -1
}

func rejectionCode(resp *http.Response) (string, rejectionReason) {
	if resp.Body == nil || resp.Body == http.NoBody {
		return "", reasonUnknown
	}
	ctx := context.Background()
	if resp.Request != nil {
		ctx = resp.Request.Context()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// A timeout must also interrupt a stalled read, including HTTP/2 streams.
	stop := context.AfterFunc(ctx, func() { resp.Body.Close() })
	defer stop()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return "", reasonUnknown
	}
	var rateCode string
	for _, key := range []string{"value", "code", "error"} {
		var code string
		if json.Unmarshal(fields[key], &code) != nil {
			continue
		}
		code = strings.ToLower(strings.TrimSpace(code))
		switch code {
		case "max_concurrent_downloads", "too_many_connections", "concurrent_limit", "connection_limit":
			return code, reasonConnectionLimit
		case "rate_limit_exceeded", "too_many_requests", "throttled", "rate_limited":
			rateCode = code
		}
	}
	if rateCode != "" {
		return rateCode, reasonRateLimit
	}
	return "", reasonUnknown
}

func classifyHTTPRejection(resp *http.Response, now time.Time) *httpRejection {
	r := &httpRejection{
		StatusCode:    resp.StatusCode,
		Reason:        reasonUnknown,
		RateLimit:     rateHeader(resp.Header, "Limit"),
		RateRemaining: rateHeader(resp.Header, "Remaining"),
	}
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch media {
	case "text/plain", "text/html", "application/json", "application/problem+json", "application/xhtml+xml", "application/xml", "text/xml", "application/octet-stream":
		r.ContentType = media
	default:
		r.ContentType = "unknown"
	}
	at, hasRetry := parseRetryAfter(resp.Header.Get("Retry-After"), now)
	if hasRetry {
		r.RetryAfter = at
		r.RetryAfterSeconds = int64(math.Ceil(at.Sub(now).Seconds()))
	}
	switch resp.StatusCode {
	case http.StatusForbidden, http.StatusTooManyRequests:
		code, reason := rejectionCode(resp)
		r.ServerCode = code
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			r.Reason = reasonRateLimit
		case reason == reasonConnectionLimit:
			r.Reason = reasonConnectionLimit
		case reason == reasonRateLimit || hasRetry:
			r.Reason = reasonRateLimit
		default:
			r.Reason = reasonAccessDenied
		}
	case http.StatusUnauthorized, http.StatusNotFound, http.StatusGone:
		r.Reason = reasonLinkExpired
	case http.StatusOK, http.StatusPartialContent:
		if isHTMLContentType(r.ContentType) {
			r.Reason = reasonHTMLResponse
		} else if resp.StatusCode == http.StatusOK {
			r.Reason = reasonRangeUnsupported
		}
	}
	return r
}

func logRejection(taskID string, job segmentJob, r *httpRejection, active, limit, nextLimit, attempt int, decision string) {
	log.Printf("download_rejection task=%q segment=%d range=%d-%d status=%d active=%d limit=%d next_limit=%d attempt=%d content_type=%q retry_after_seconds=%d rate_limit=%d remaining=%d server_code=%q reason=%s decision=%s",
		taskID, job.id, job.start, job.end, r.StatusCode, active, limit, nextLimit, attempt, r.ContentType, r.RetryAfterSeconds, r.RateLimit, r.RateRemaining, r.ServerCode, r.Reason, decision)
}

// verificationOffsetLocked prefers a saved byte so that a successful probe
// verifies file contents as well as range support.
func (t *DownloadTask) verificationOffsetLocked() (int64, bool) {
	savedZero := false
	for _, seg := range t.Segments {
		if seg.CurrentByte > seg.StartByte {
			if seg.CurrentByte > 1 {
				return seg.CurrentByte - 1, true
			}
			savedZero = true
		}
	}
	if t.TotalSize > 1 {
		return 1, false
	}
	return 0, savedZero
}

func verifyResumeProbe(ctx context.Context, task *DownloadTask, headers map[string]string, file io.ReaderAt) error {
	task.mu.Lock()
	offset, saved := task.verificationOffsetLocked()
	rawURL, filename, etag := task.URL, task.Filename, task.ETag
	size, downloaded := task.TotalSize, task.Downloaded
	task.mu.Unlock()
	probe, err := probeRange(ctx, rawURL, headers, filename, true, offset, etag, true)
	if err != nil {
		return err
	}
	if size > 0 && probe.TotalSize < 0 {
		return &errNonRetryable{err: errors.New("the website did not confirm the file size in Content-Range")}
	}
	if err := probe.validateResume(size, downloaded, etag); err != nil {
		return &errNonRetryable{err: err}
	}
	if etag != "" && etag != probe.ETag {
		return &errNonRetryable{err: errors.New("the website did not confirm the same file version")}
	}
	if saved {
		var b [1]byte
		if _, err := file.ReadAt(b[:], offset); err != nil {
			return &errNonRetryable{err: fmt.Errorf("could not read saved byte: %w", err)}
		}
		if probe.sample != b[0] {
			return &errNonRetryable{err: errors.New("the file differs from the saved download; start a new download")}
		}
	}
	return nil
}

// Only the coordinator mutates this state. Keep the restriction budget across
// network retries, independent of RetryCount (which resets on byte progress).
type recoveryState struct {
	limit              int
	generation         uint64
	actionVersion      uint64
	blockedUntil       time.Time
	verifyNeeded       bool
	verified           bool
	restrictionRounds  int
	singleConn403Count int
}

type segmentJob struct {
	id         int
	start, end int64
	generation uint64
}

func (s *recoveryState) logExpiry(id string, job segmentJob, active int, expired *errLinkExpired) {
	if expired.rejection != nil {
		logRejection(id, job, expired.rejection, active, s.limit, s.limit, s.restrictionRounds, "link_expired")
	}
}

func (s *recoveryState) syncLimitLocked(t *DownloadTask) {
	if t.Connections <= 0 {
		t.Connections = 8
	}
	if t.EffectiveConnections <= 0 {
		t.EffectiveConnections = t.Connections
	}
	if s.actionVersion != t.actionVersion {
		s.generation++
		s.actionVersion = t.actionVersion
	}
	s.limit = t.EffectiveConnections
}

func (s *recoveryState) blockUntil(at time.Time) {
	if at.After(s.blockedUntil) {
		s.blockedUntil = at
	}
}

// A wave of simultaneous failures counts once. Late results can extend a
// server deadline, but cannot halve a newer limit or override a user edit.
func (m *Manager) recordRejection(t *DownloadTask, s *recoveryState, job segmentJob, active int, r *httpRejection) error {
	auto := m.GetSettings().AutoReduceConnections
	t.mu.Lock()
	s.syncLimitLocked(t)
	limit := s.limit
	current := job.generation == s.generation
	if current {
		s.generation++
		s.restrictionRounds++
		if auto && limit > 1 {
			s.limit = limit / 2
			t.EffectiveConnections = s.limit
		}
	}
	t.RecoveryReason = string(r.Reason)
	t.StatusCode = r.StatusCode
	t.UpdatedAt = time.Now()
	t.mu.Unlock()

	decision := "retry"
	var stop error
	if r.Reason == reasonAccessDenied {
		s.verifyNeeded = true
		decision = "verify"
		if current && limit == 1 && s.verified {
			s.singleConn403Count++
			if s.singleConn403Count >= 2 {
				decision = "link_expired"
				stop = &errLinkExpired{StatusCode: r.StatusCode, Reason: "The website accepted a range check but rejected file transfers (HTTP 403). Try a new link to the same file."}
			}
		}
	} else {
		if len(m.restrictionSchedule) > 0 {
			index := min(max(s.restrictionRounds-1, 0), len(m.restrictionSchedule)-1)
			s.blockUntil(time.Now().Add(m.restrictionSchedule[index]))
		}
		s.blockUntil(r.RetryAfter)
	}
	if time.Until(r.RetryAfter) > m.maxAutoRetryAfter {
		decision = "retry_later"
		stop = &errNonRetryable{err: fmt.Errorf("%s The server requested a wait of %d seconds. Try again later.", r, r.RetryAfterSeconds)}
	} else if stop == nil && s.restrictionRounds > m.maxRestrictionRounds {
		decision = "stop"
		stop = &errNonRetryable{err: fmt.Errorf("%s Automatic retries stopped after %d attempts. Try again later.", r, m.maxRestrictionRounds)}
	}
	logRejection(t.ID, job, r, active, limit, s.limit, s.restrictionRounds, decision)
	if limit != s.limit {
		m.saveState()
		m.notifyUpdate()
	}
	return stop
}

func (t *DownloadTask) retryMessageLocked(remaining time.Duration) string {
	seconds := int(math.Ceil(max(remaining.Seconds(), 0)))
	var cause string
	switch rejectionReason(t.RecoveryReason) {
	case reasonAccessDenied:
		return fmt.Sprintf("The website denied a transfer. Checking the link in %ds...", seconds)
	case reasonConnectionLimit:
		cause = "Server limited connections."
	case reasonRateLimit:
		cause = "Server limited requests."
	default:
		return formatRetryStatusMessage(t.RetryCount, t.MaxRetries, remaining, t.LastError)
	}
	unit := "connections"
	if t.EffectiveConnections == 1 {
		unit = "connection"
	}
	return fmt.Sprintf("%s Retrying with %d %s in %ds...", cause, t.EffectiveConnections, unit, seconds)
}

// Called only when no workers remain. A connection change updates admission
// immediately, but only an explicit Resume can skip the server's cooldown.
func (m *Manager) waitRetry(ctx context.Context, t *DownloadTask, s *recoveryState, next DownloadStatus) error {
	until := s.blockedUntil
	s.blockedUntil = time.Time{}
	if !until.After(time.Now()) {
		return ctx.Err()
	}
	wake := make(chan struct{})
	t.mu.Lock()
	t.retryWakeCh = wake
	t.Status = StatusRetrying
	t.Speed, t.ETA = 0, 0
	t.NextRetryAt = &until
	t.Error = t.retryMessageLocked(time.Until(until))
	t.UpdatedAt = time.Now()
	t.mu.Unlock()
	m.saveState()
	m.notifyUpdate()

	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
wait:
	for {
		select {
		case <-ctx.Done():
			break wait
		case <-wake:
			break wait
		case <-timer.C:
			break wait
		case <-t.connWakeCh:
			t.mu.Lock()
			s.syncLimitLocked(t)
			t.mu.Unlock()
		}
	}
	t.mu.Lock()
	t.retryWakeCh = nil
	t.NextRetryAt = nil
	t.Error = ""
	t.Status = next
	t.UpdatedAt = time.Now()
	t.mu.Unlock()
	return ctx.Err()
}
