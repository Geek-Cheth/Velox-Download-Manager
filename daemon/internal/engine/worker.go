package engine

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// errLinkExpired indicates the server rejected the request or returned an HTML error/login page
// in place of expected binary content, meaning the download link likely expired.
type errLinkExpired struct {
	StatusCode int
	Reason     string
	rejection  *httpRejection
}

func (e *errLinkExpired) Error() string {
	return e.Reason
}

// probeResult contains metadata discovered from probing the target URL.
type probeResult struct {
	FinalURL      string
	ETag          string
	Filename      string
	TotalSize     int64
	SupportsRange bool
	StatusCode    int
	ContentType   string
	sample        byte
}

func strongETag(value string) string {
	// A weak ETag can identify equivalent but byte-wise different content.
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' || strings.Contains(value[1:len(value)-1], `"`) {
		return ""
	}
	return value
}

func (p *probeResult) validateResume(totalSize, downloaded int64, savedETag string) error {
	if totalSize > 0 && p.TotalSize >= 0 && p.TotalSize != totalSize {
		return fmt.Errorf("replacement URL has a different file size (%d vs %d bytes)", p.TotalSize, totalSize)
	}
	if p.TotalSize >= 0 && p.TotalSize < downloaded {
		return fmt.Errorf("replacement file is smaller than the %d bytes already downloaded", downloaded)
	}
	if downloaded > 0 && !p.SupportsRange {
		return errors.New("replacement URL does not support byte-range resume")
	}
	if downloaded > 0 && savedETag != "" && savedETag != p.ETag {
		return errors.New("the site could not confirm the same file version; use the original file or start a new download")
	}
	return nil
}

var errTooManyRedirects = errors.New("stopped after 10 redirects")

func checkDownloadRedirect(req *http.Request, via []*http.Request) error {
	// A custom policy replaces net/http's default redirect limit.
	if len(via) >= 10 {
		return errTooManyRedirects
	}
	// net/http copies the initial headers on every hop and can synthesize
	// a Referer from the previous (possibly signed) URL.
	if ref := via[0].Header.Get("Referer"); ref != "" {
		req.Header.Set("Referer", ref)
	} else {
		req.Header.Del("Referer")
	}
	for _, prior := range via {
		if !isSameOrigin(prior.URL.String(), req.URL.String()) {
			// Keep only transfer headers once the chain leaves the origin.
			// Custom headers can carry credentials under arbitrary names.
			for key := range req.Header {
				switch key {
				case "Range", "If-Range", "User-Agent":
				default:
					delete(req.Header, key)
				}
			}
			req.URL.User = nil // Prevent net/http from adding Basic auth.
			return nil
		}
		// Captured cookies have no Path metadata. Never expand their scope.
		if prior.URL.EscapedPath() != req.URL.EscapedPath() {
			req.Header.Del("Cookie")
			req.Header.Del("Cookie2")
		}
	}
	return nil
}

var sharedHTTPClient = &http.Client{
	CheckRedirect: checkDownloadRedirect,
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	},
}

func isHTMLContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if idx := strings.Index(ct, ";"); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	return ct == "text/html" || ct == "application/xhtml+xml"
}

func expectsHTMLFilename(filename string) bool {
	lower := strings.ToLower(filename)
	return strings.HasSuffix(lower, ".html") ||
		strings.HasSuffix(lower, ".htm") ||
		strings.HasSuffix(lower, ".xhtml")
}

func applyHeaders(req *http.Request, headers map[string]string) {
	hasUA := false
	for k, v := range headers {
		if strings.TrimSpace(v) == "" {
			continue
		}
		canonical := http.CanonicalHeaderKey(k)
		if isManagedHTTPHeader(canonical) || canonical == "If-Range" {
			continue
		}
		if canonical == "User-Agent" {
			hasUA = true
		}
		req.Header.Set(canonical, v)
	}
	if !hasUA {
		req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	}
}

func downloadRequest(ctx context.Context, rawURL string, headers map[string]string, byteRange, etag string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &errNonRetryable{err: errors.New("invalid URL: could not create download request")}
	}
	applyHeaders(req, headers)
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
		if etag != "" {
			req.Header.Set("If-Range", etag)
		}
	}
	resp, err := sharedHTTPClient.Do(req)
	if err == nil {
		return resp, nil
	}
	// Both url.Error and its cause (e.g. a malformed Location) can quote
	// private URLs. Only expose known, URL-free reasons to task state.
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var network net.Error
	var op *net.OpError
	switch {
	case errors.Is(err, context.Canceled):
		return nil, context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return nil, context.DeadlineExceeded
	case errors.Is(err, errTooManyRedirects):
		return nil, errTooManyRedirects
	case errors.As(err, &network) && network.Timeout():
		return nil, errors.New("download request timed out")
	case errors.As(err, &dns):
		return nil, errors.New("could not resolve the download host")
	case errors.As(err, &cert):
		return nil, errors.New("could not verify the download server's certificate")
	case errors.As(err, &op) && op.Op == "dial":
		return nil, errors.New("could not connect to the download server")
	default:
		return nil, errors.New("download request failed")
	}
}

// A negative start denotes an unsatisfied range, and a negative total denotes an unknown length.
type contentRange struct {
	start, end, total int64
}

func parseContentRange(header string) (contentRange, bool) {
	unknown := contentRange{-1, -1, -1}
	header = strings.TrimSpace(header)
	spIdx := strings.IndexAny(header, " \t")
	if spIdx < 0 || !strings.EqualFold(header[:spIdx], "bytes") {
		return unknown, false
	}
	spec := strings.TrimSpace(header[spIdx+1:])
	parts := strings.Split(spec, "/")
	if len(parts) != 2 {
		return unknown, false
	}
	rangePart := strings.TrimSpace(parts[0])
	totalPart := strings.TrimSpace(parts[1])
	if rangePart == "" || totalPart == "" {
		return unknown, false
	}

	total := int64(-1)
	if totalPart != "*" {
		parsed, err := strconv.ParseInt(totalPart, 10, 64)
		if err != nil || parsed < 0 {
			return unknown, false
		}
		total = parsed
	}

	if rangePart == "*" {
		return contentRange{-1, -1, total}, true
	}

	bounds := strings.Split(rangePart, "-")
	if len(bounds) != 2 {
		return unknown, false
	}
	start, err1 := strconv.ParseInt(strings.TrimSpace(bounds[0]), 10, 64)
	end, err2 := strconv.ParseInt(strings.TrimSpace(bounds[1]), 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return unknown, false
	}
	if total >= 0 && total <= end {
		return unknown, false
	}
	return contentRange{start, end, total}, true
}

// A 206 status and a matching body length alone cannot establish the byte offset.
func responseRange(resp *http.Response, start, end, knownSize int64) (contentRange, error) {
	headers := resp.Header.Values("Content-Range")
	if len(headers) != 1 {
		return contentRange{}, fmt.Errorf("expected one Content-Range header for byte %d, got %d", start, len(headers))
	}
	header := headers[0]
	r, ok := parseContentRange(header)
	if !ok || r.start != start || (end >= 0 && r.end > end) {
		return r, fmt.Errorf("invalid Content-Range for requested range starting at byte %d", start)
	}
	if knownSize >= 0 && (r.end >= knownSize || (r.total >= 0 && r.total != knownSize)) {
		return r, fmt.Errorf("Content-Range disagrees with expected file size %d", knownSize)
	}
	if resp.ContentLength >= 0 && resp.ContentLength-1 != r.end-r.start {
		return r, fmt.Errorf("Content-Length %d disagrees with Content-Range", resp.ContentLength)
	}
	return r, nil
}

func extractFilenameFromResponse(resp *http.Response, rawURL string) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if fn := params["filename"]; fn != "" {
				return SanitizeFilename(fn)
			}
			if fnStar := params["filename*"]; fnStar != "" {
				// RFC 5987 format: UTF-8''encoded-name
				if idx := strings.Index(fnStar, "''"); idx >= 0 {
					if decoded, err := url.PathUnescape(fnStar[idx+2:]); err == nil && decoded != "" {
						return SanitizeFilename(decoded)
					}
				}
			}
		}
	}

	targetURL := rawURL
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		targetURL = resp.Request.URL.String()
	}
	if name := filenameFromURL(targetURL); name != "" {
		return name
	}
	return "download.bin"
}

func filenameFromURL(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil {
		base, err := url.PathUnescape(path.Base(u.EscapedPath()))
		if err != nil {
			base = path.Base(u.Path)
		}
		if base != "" && base != "/" && base != "." {
			return SanitizeFilename(base)
		}
	}
	return ""
}

func isExpiryStatusCode(code int) bool {
	return code == http.StatusUnauthorized ||
		code == http.StatusForbidden ||
		code == http.StatusNotFound ||
		code == http.StatusGone
}

// probeURL inspects the remote resource using a 1-byte Range request.
func probeURL(ctx context.Context, rawURL string, headers map[string]string, knownFilename string, checkHTML bool, offset int64) (*probeResult, error) {
	return probeRange(ctx, rawURL, headers, knownFilename, checkHTML, offset, "", false)
}

func probeRange(ctx context.Context, rawURL string, headers map[string]string, knownFilename string, checkHTML bool, offset int64, etag string, verify bool) (*probeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := downloadRequest(ctx, rawURL, headers, fmt.Sprintf("bytes=%d-%d", offset, offset), etag)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Some servers return 416 Range Not Satisfiable for 0-byte files (often with Content-Range: bytes */0)
	// or if they dislike bytes=0-0. Retry once without Range header to determine actual response.
	knownZeroFrom416 := false
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		if verify {
			return nil, &errNonRetryable{err: errors.New("the website rejected the saved byte range (HTTP 416)")}
		}
		cr, ok := parseContentRange(resp.Header.Get("Content-Range"))
		knownZeroFrom416 = ok && cr.start < 0 && cr.total == 0

		resp2, err := downloadRequest(ctx, rawURL, headers, "", "")
		if err != nil {
			return nil, err
		}
		defer resp2.Body.Close()

		if resp2.StatusCode == http.StatusPartialContent {
			return nil, errors.New("server returned partial content to an un-ranged request")
		}
		resp = resp2
	}

	if isExpiryStatusCode(resp.StatusCode) || resp.StatusCode == http.StatusTooManyRequests {
		rej := classifyHTTPRejection(resp, time.Now())
		if rej.Reason == reasonRateLimit || rej.Reason == reasonConnectionLimit {
			return nil, rej
		}
		return nil, &errLinkExpired{
			StatusCode: resp.StatusCode,
			Reason:     fmt.Sprintf("The website rejected this link (HTTP %d). Try a new link to the same file.", resp.StatusCode),
			rejection:  rej,
		}
	}
	ct := resp.Header.Get("Content-Type")
	if checkHTML && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) &&
		isHTMLContentType(ct) && !expectsHTMLFilename(knownFilename) {
		return nil, &errLinkExpired{
			StatusCode: resp.StatusCode,
			Reason:     "The website returned an HTML page instead of a file. Sign in if needed and try a new download link.",
			rejection:  classifyHTTPRejection(resp, time.Now()),
		}
	}

	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	res := &probeResult{
		FinalURL:    finalURL,
		ETag:        strongETag(resp.Header.Get("ETag")),
		Filename:    extractFilenameFromResponse(resp, rawURL),
		StatusCode:  resp.StatusCode,
		ContentType: ct,
	}

	switch resp.StatusCode {
	case http.StatusPartialContent:
		r, err := responseRange(resp, offset, offset, -1)
		if err != nil {
			return nil, &errNonRetryable{err: err}
		}
		res.TotalSize = r.total
		res.SupportsRange = true
	case http.StatusOK:
		if verify {
			return nil, &errNonRetryable{err: errors.New("the website did not confirm byte-range resume for this file version")}
		}
		res.TotalSize = resp.ContentLength
		if knownZeroFrom416 && res.TotalSize < 0 {
			res.TotalSize = 0
		}
	case http.StatusRequestedRangeNotSatisfiable:
		if !knownZeroFrom416 {
			return nil, fmt.Errorf("server returned HTTP %d", resp.StatusCode)
		}
		res.TotalSize = 0
	default:
		return nil, fmt.Errorf("server returned HTTP %d", resp.StatusCode)
	}

	if res.SupportsRange || res.TotalSize > 0 {
		var sample [1]byte
		if _, err := io.ReadFull(resp.Body, sample[:]); err != nil {
			return nil, errors.New("could not read a byte from the download")
		}
		res.sample = sample[0]
	}
	return res, nil
}

// downloadSegment fetches a single segment's remaining byte range and writes directly via WriteAt.
func downloadSegment(
	ctx context.Context,
	taskURL string,
	headers map[string]string,
	etag string,
	supportsRange bool,
	knownSize int64,
	filename string,
	startOffset int64,
	endByte int64,
	file io.WriterAt,
	limiter *rateLimiter,
	readTimeout time.Duration,
	onBytes func(n int64),
	onStatus func(status SegmentStatus, errMsg string),
) error {
	cur := startOffset
	if endByte >= 0 && cur > endByte {
		onStatus(SegmentCompleted, "")
		return nil
	}

	// Cancel only this request on a stalled read. The task can still retry.
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var byteRange string
	if supportsRange {
		if endByte >= 0 {
			byteRange = fmt.Sprintf("bytes=%d-%d", cur, endByte)
		} else {
			byteRange = fmt.Sprintf("bytes=%d-", cur)
		}
	}

	onStatus(SegmentDownloading, "")

	resp, err := downloadRequest(reqCtx, taskURL, headers, byteRange, etag)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			onStatus(SegmentPaused, "")
			return err
		}
		onStatus(SegmentError, err.Error())
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		rej := classifyHTTPRejection(resp, time.Now())
		onStatus(SegmentPending, "")
		return rej
	}
	if isExpiryStatusCode(resp.StatusCode) {
		reason := fmt.Sprintf("The website rejected this link (HTTP %d). Try a new link to the same file.", resp.StatusCode)
		onStatus(SegmentError, reason)
		return &errLinkExpired{StatusCode: resp.StatusCode, Reason: reason, rejection: classifyHTTPRejection(resp, time.Now())}
	}

	ct := resp.Header.Get("Content-Type")
	if (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) &&
		(knownSize > 0 || cur > 0) && isHTMLContentType(ct) && !expectsHTMLFilename(filename) {
		reason := "The website returned an HTML page instead of a file. Sign in if needed and try a new download link."
		onStatus(SegmentError, reason)
		return &errLinkExpired{StatusCode: resp.StatusCode, Reason: reason, rejection: classifyHTTPRejection(resp, time.Now())}
	}
	if supportsRange && resp.StatusCode == http.StatusOK && cur > 0 {
		reason := "The website didn’t resume the file. Try another link to the same file."
		onStatus(SegmentError, reason)
		return &errLinkExpired{StatusCode: resp.StatusCode, Reason: reason, rejection: classifyHTTPRejection(resp, time.Now())}
	}
	// A full response to If-Range means the server didn't validate our version.
	// Reject it even for the first segment, before committing any bytes.
	if supportsRange && etag != "" && (resp.StatusCode == http.StatusOK ||
		(resp.StatusCode == http.StatusPartialContent && resp.Header.Get("ETag") != "" && resp.Header.Get("ETag") != etag)) {
		err := errors.New("the file changed during download; start a new download")
		onStatus(SegmentError, err.Error())
		return &errNonRetryable{err: err}
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		errMsg := fmt.Sprintf("server returned HTTP %d", resp.StatusCode)
		onStatus(SegmentError, errMsg)
		return errors.New(errMsg)
	}
	if !supportsRange && resp.StatusCode == http.StatusPartialContent {
		err := errors.New("server returned partial content to an un-ranged request")
		onStatus(SegmentError, err.Error())
		return &errNonRetryable{err: err}
	}
	if resp.StatusCode == http.StatusOK && knownSize > 0 && resp.ContentLength >= 0 && resp.ContentLength != knownSize {
		err := fmt.Errorf("Content-Length %d disagrees with expected file size %d", resp.ContentLength, knownSize)
		onStatus(SegmentError, err.Error())
		return &errNonRetryable{err: err}
	}
	checkEOF := !supportsRange && knownSize > 0 && resp.ContentLength < 0
	var body io.Reader = resp.Body
	if resp.StatusCode == http.StatusPartialContent {
		r, err := responseRange(resp, startOffset, endByte, knownSize)
		if err != nil {
			onStatus(SegmentError, err.Error())
			return &errNonRetryable{err: err}
		}
		body = io.LimitReader(body, r.end-r.start+1)
		if endByte < 0 {
			endByte = r.end
			if r.total >= 0 {
				endByte = r.total - 1
			}
		}
	}

	buf := make([]byte, 16*1024)
	var readTimer *time.Timer
	for {
		if ctx.Err() != nil {
			onStatus(SegmentPaused, "")
			return ctx.Err()
		}

		readSize := len(buf)
		if limiter != nil {
			readSize = limiter.readSize(readSize)
		}
		// Only time network reads. A shared speed limit may deliberately
		// block a segment for longer than the inactivity timeout.
		if readTimer == nil {
			readTimer = time.AfterFunc(readTimeout, cancel)
		} else {
			readTimer.Reset(readTimeout)
		}
		n, readErr := body.Read(buf[:readSize])
		if !readTimer.Stop() && ctx.Err() == nil {
			err := fmt.Errorf("no download data received for %s: %w", readTimeout, context.DeadlineExceeded)
			onStatus(SegmentError, err.Error())
			return err
		}
		if n > 0 {
			writeLen := int64(n)
			if endByte >= 0 {
				remaining := endByte - cur + 1
				if checkEOF && writeLen > remaining {
					err := fmt.Errorf("response exceeds expected file size %d", knownSize)
					onStatus(SegmentError, err.Error())
					return &errNonRetryable{err: err}
				}
				if remaining <= 0 {
					onStatus(SegmentCompleted, "")
					return nil
				}
				if writeLen > remaining {
					writeLen = remaining
				}
			}

			// A paused task must only checkpoint bytes that have been paid
			// for. Otherwise a pause/resume can bypass every pending wait.
			if limiter != nil {
				if err := limiter.WaitN(ctx, int(writeLen)); err != nil {
					onStatus(SegmentPaused, "")
					return err
				}
			}
			written, writeErr := file.WriteAt(buf[:writeLen], cur)
			if writeErr != nil {
				onStatus(SegmentError, writeErr.Error())
				if isDiskFullError(writeErr) {
					return &errNonRetryable{err: writeErr}
				}
				return writeErr
			}
			if int64(written) > 0 {
				cur += int64(written)
				onBytes(int64(written))
			}

			if endByte >= 0 && cur > endByte && !checkEOF {
				onStatus(SegmentCompleted, "")
				return nil
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if endByte >= 0 && cur <= endByte {
					errMsg := fmt.Sprintf("unexpected EOF at byte %d (expected through %d)", cur, endByte)
					onStatus(SegmentError, errMsg)
					return errors.New(errMsg)
				}
				onStatus(SegmentCompleted, "")
				return nil
			}
			if errors.Is(readErr, context.Canceled) || ctx.Err() != nil {
				onStatus(SegmentPaused, "")
				return context.Canceled
			}
			// Protocol errors can include arbitrary text from the remote server.
			err := errors.New("the server interrupted the download")
			onStatus(SegmentError, err.Error())
			return err
		}
	}
}
