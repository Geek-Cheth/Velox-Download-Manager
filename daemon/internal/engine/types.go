package engine

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// DownloadStatus represents the lifecycle state of a download task.
type DownloadStatus string

const (
	StatusQueued      DownloadStatus = "queued"
	StatusProbing     DownloadStatus = "probing"
	StatusDownloading DownloadStatus = "downloading"
	StatusPaused      DownloadStatus = "paused"
	StatusRetrying    DownloadStatus = "retrying"
	StatusCompleted   DownloadStatus = "completed"
	StatusError       DownloadStatus = "error"
	StatusLinkExpired DownloadStatus = "link_expired"
	StatusCanceled    DownloadStatus = "canceled"
)

// SegmentStatus represents the state of an individual byte-range segment.
type SegmentStatus string

const (
	SegmentPending     SegmentStatus = "pending"
	SegmentDownloading SegmentStatus = "downloading"
	SegmentPaused      SegmentStatus = "paused"
	SegmentCompleted   SegmentStatus = "completed"
	SegmentError       SegmentStatus = "error"
)

// Segment tracks a contiguous byte range [StartByte, EndByte] written to the temp file.
type Segment struct {
	ID          int           `json:"id"`
	StartByte   int64         `json:"startByte"`
	CurrentByte int64         `json:"currentByte"`
	EndByte     int64         `json:"endByte"`
	Status      SegmentStatus `json:"status"`
	Error       string        `json:"error,omitempty"`
}

// DownloadTask represents a single managed download and its resumable metadata.
type DownloadTask struct {
	ID                   string            `json:"id"`
	URL                  string            `json:"url"`
	ExpectedURL          string            `json:"expectedUrl,omitempty"` // Download origin after redirects.
	ETag                 string            `json:"etag,omitempty"`        // Strong file version for range requests and resume.
	PageURL              string            `json:"pageUrl,omitempty"`
	Filename             string            `json:"filename"`
	OriginalFilename     string            `json:"originalFilename,omitempty"`
	SaveDir              string            `json:"saveDir"`
	TargetPath           string            `json:"targetPath"`
	TempPath             string            `json:"tempPath"`
	TotalSize            int64             `json:"totalSize"`
	Downloaded           int64             `json:"downloaded"`
	Speed                int64             `json:"speed"`
	ETA                  int64             `json:"eta"`
	SupportsRange        bool              `json:"supportsRange"`
	Connections          int               `json:"connections"`
	EffectiveConnections int               `json:"effectiveConnections,omitempty"`
	ActiveConnections    int               `json:"activeConnections,omitempty"`
	RecoveryReason       string            `json:"recoveryReason,omitempty"`
	SpeedLimitKBPS       int64             `json:"speedLimitKbps"`
	Status               DownloadStatus    `json:"status"`
	Error                string            `json:"error,omitempty"`
	LastError            string            `json:"lastError,omitempty"`
	RetryCount           int               `json:"retryCount"`
	MaxRetries           int               `json:"maxRetries"`
	NextRetryAt          *time.Time        `json:"nextRetryAt,omitempty"`
	StatusCode           int               `json:"statusCode,omitempty"`
	Headers              map[string]string `json:"headers,omitempty"`
	Category             string            `json:"category"`
	Segments             []*Segment        `json:"segments"`
	CreatedAt            time.Time         `json:"createdAt"`
	UpdatedAt            time.Time         `json:"updatedAt"`
	CompletedAt          *time.Time        `json:"completedAt,omitempty"`

	mu            sync.Mutex
	secretHeaders map[string]string
	actionVersion uint64 // Explicit lifecycle actions invalidate older replacement URL checks.
	pendingProbe  *probeResult
	running       bool
	doneCh        chan struct{}
	runCancel     context.CancelFunc
	stopReason    DownloadStatus
	lastSpeedAt   time.Time
	lastBytes     int64
	etaSpeed      float64
	runStartAt    time.Time
	runStartBytes int64
	limiter       *rateLimiter
	retryWakeCh   chan struct{}
	connWakeCh    chan struct{}
}

func isCredentialHeader(canonicalKey string) bool {
	switch http.CanonicalHeaderKey(strings.TrimSpace(canonicalKey)) {
	case "Cookie",
		"Cookie2",
		"Set-Cookie",
		"Set-Cookie2",
		"Authorization",
		"Proxy-Authorization",
		"Www-Authenticate",
		"Proxy-Authenticate",
		"X-Auth-Token",
		"X-Api-Key",
		"X-Access-Token",
		"X-Session-Token",
		"X-Csrf-Token",
		"X-Xsrf-Token",
		"X-Dlm-Token",
		"X-Amz-Security-Token":
		return true
	default:
		return false
	}
}

func isManagedHTTPHeader(canonicalKey string) bool {
	switch canonicalKey {
	case "Host", "Range", "Content-Length":
		return true
	default:
		return false
	}
}

func applyHeaderUpdates(public, secret, updates map[string]string) (map[string]string, map[string]string) {
	for k, v := range updates {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if ck == "" || isManagedHTTPHeader(ck) {
			continue
		}
		if strings.TrimSpace(v) == "" {
			delete(public, ck)
			delete(secret, ck)
			continue
		}
		if isCredentialHeader(ck) {
			delete(public, ck)
			if secret == nil {
				secret = make(map[string]string)
			}
			secret[ck] = v
		} else {
			delete(secret, ck)
			if public == nil {
				public = make(map[string]string)
			}
			public[ck] = v
		}
	}
	if len(public) == 0 {
		public = nil
	}
	if len(secret) == 0 {
		secret = nil
	}
	return public, secret
}

func sanitizePublicHeaders(raw map[string]string) (map[string]string, bool) {
	if raw == nil {
		return nil, false
	}
	if len(raw) == 0 {
		return nil, true
	}
	cleaned := make(map[string]string, len(raw))
	changed := false
	for k, v := range raw {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if ck == "" || strings.TrimSpace(v) == "" || isManagedHTTPHeader(ck) || isCredentialHeader(ck) {
			changed = true
			continue
		}
		if ck != k {
			changed = true
		}
		cleaned[ck] = v
	}
	if len(cleaned) == 0 {
		return nil, true
	}
	return cleaned, changed
}

func effectiveHeaders(public, secret map[string]string) map[string]string {
	total := len(public) + len(secret)
	if total == 0 {
		return nil
	}
	out := make(map[string]string, total)
	for k, v := range public {
		if strings.TrimSpace(v) == "" {
			continue
		}
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if ck == "" || isManagedHTTPHeader(ck) {
			continue
		}
		out[ck] = v
	}
	for k, v := range secret {
		if strings.TrimSpace(v) == "" {
			continue
		}
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if ck == "" || isManagedHTTPHeader(ck) {
			continue
		}
		out[ck] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Clone returns a deep copy of the DownloadTask safe for concurrent JSON serialization.
func (t *DownloadTask) Clone() *DownloadTask {
	t.mu.Lock()
	defer t.mu.Unlock()

	cp := &DownloadTask{
		ID:                   t.ID,
		URL:                  t.URL,
		ExpectedURL:          t.ExpectedURL,
		ETag:                 t.ETag,
		PageURL:              t.PageURL,
		Filename:             t.Filename,
		OriginalFilename:     t.OriginalFilename,
		SaveDir:              t.SaveDir,
		TargetPath:           t.TargetPath,
		TempPath:             t.TempPath,
		TotalSize:            t.TotalSize,
		Downloaded:           t.Downloaded,
		Speed:                t.Speed,
		ETA:                  t.ETA,
		SupportsRange:        t.SupportsRange,
		Connections:          t.Connections,
		EffectiveConnections: t.EffectiveConnections,
		ActiveConnections:    t.ActiveConnections,
		RecoveryReason:       t.RecoveryReason,
		SpeedLimitKBPS:       t.SpeedLimitKBPS,
		Status:               t.Status,
		Error:                t.Error,
		LastError:            t.LastError,
		RetryCount:           t.RetryCount,
		MaxRetries:           t.MaxRetries,
		StatusCode:           t.StatusCode,
		Category:             t.Category,
		CreatedAt:            t.CreatedAt,
		UpdatedAt:            t.UpdatedAt,
	}

	if cleaned, _ := sanitizePublicHeaders(t.Headers); len(cleaned) > 0 {
		cp.Headers = cleaned
	}
	if t.Segments != nil {
		cp.Segments = make([]*Segment, len(t.Segments))
		for i, s := range t.Segments {
			sc := *s
			cp.Segments[i] = &sc
		}
	}
	if t.NextRetryAt != nil {
		nr := *t.NextRetryAt
		cp.NextRetryAt = &nr
	}
	if t.CompletedAt != nil {
		ca := *t.CompletedAt
		cp.CompletedAt = &ca
	}
	return cp
}

// AwaitRefreshState indicates the daemon is waiting for the browser extension
// to capture a fresh download link for an existing expired/paused task.
type AwaitRefreshState struct {
	Active           bool      `json:"active"`
	TaskID           string    `json:"taskId,omitempty"`
	Filename         string    `json:"filename,omitempty"`
	OriginalFilename string    `json:"originalFilename,omitempty"`
	ExpectedURL      string    `json:"expectedUrl,omitempty"` // Download origin only, excluding credentials and signed paths/queries.
	PageURL          string    `json:"pageUrl,omitempty"`
	TotalSize        int64     `json:"totalSize,omitempty"`
	StartedAt        time.Time `json:"startedAt,omitempty"`
}

// Settings holds persistent user preferences for the download engine and browser extension.
type Settings struct {
	DownloadDir           string `json:"downloadDir"`
	DefaultConnections    int    `json:"defaultConnections"`
	AutoReduceConnections bool   `json:"autoReduceConnections"`
	MaxConcurrent         int    `json:"maxConcurrent"`
	InterceptEnabled      bool   `json:"interceptEnabled"`
	MinInterceptSizeKB    int    `json:"minInterceptSizeKb"`
}

// AddDownloadRequest is the payload to create a new download or fulfill an awaited refresh.
type AddDownloadRequest struct {
	URL            string            `json:"url"`
	PageURL        string            `json:"pageUrl,omitempty"`
	Filename       string            `json:"filename,omitempty"`
	SaveDir        string            `json:"saveDir,omitempty"`
	Connections    int               `json:"connections,omitempty"`
	SpeedLimitKBPS int64             `json:"speedLimitKbps,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	RefreshTaskID  string            `json:"refreshTaskId,omitempty"`
}

// RefreshURLRequest is the payload to replace a task's URL and headers while keeping downloaded parts.
type RefreshURLRequest struct {
	URL     string            `json:"url"`
	PageURL string            `json:"pageUrl,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// StateSnapshot represents the full manager state pushed to the UI and browser extension.
type StateSnapshot struct {
	Downloads    []*DownloadTask   `json:"downloads"`
	AwaitRefresh AwaitRefreshState `json:"awaitRefresh"`
	Settings     Settings          `json:"settings"`
	GlobalSpeed  int64             `json:"globalSpeed"`
	ActiveCount  int               `json:"activeCount"`
}

// Event is pushed over WebSocket to UI and extension clients.
type Event struct {
	Type string      `json:"type"`
	Data interface{} `json:"data"`
}

// InferCategory categorizes a file by extension.
func InferCategory(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".zip", ".rar", ".7z", ".tar", ".gz", ".bz2", ".xz", ".zst", ".iso":
		return "compressed"
	case ".mp4", ".mkv", ".avi", ".mov", ".webm", ".flv", ".wmv", ".m4v":
		return "video"
	case ".mp3", ".flac", ".wav", ".aac", ".ogg", ".m4a", ".opus":
		return "audio"
	case ".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".txt", ".md", ".csv", ".epub":
		return "document"
	case ".exe", ".msi", ".deb", ".rpm", ".appimage", ".dmg", ".pkg", ".apk", ".sh", ".bat":
		return "program"
	default:
		return "other"
	}
}

// SanitizeFilename strips unsafe path characters across Linux and Windows.
func SanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	// Extract only base name in case a relative path was passed (handle both / and \).
	name = strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f:
			return -1
		case strings.ContainsRune(`<>:"/\|?*`, r):
			return '_'
		}
		return r
	}, name)
	name = strings.Trim(name, " .")
	if name == "" {
		return "download"
	}

	// Leave room for a collision suffix and .dlmpart on NTFS. A non-BMP
	// rune occupies two UTF-16 units and must never be split.
	const limit = 200
	name = truncateFilename(name, limit)
	stem, _, _ := strings.Cut(name, ".")
	switch strings.ToUpper(strings.TrimSpace(stem)) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return truncateFilename("_"+name, limit)
	}
	return name
}

func truncateFilename(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	ext := filepath.Ext(name)
	if len(ext) > 33 || utf8.RuneCountInString(ext) > 33 { // dot and up to 32 bytes/characters
		ext = ""
	}
	base := strings.TrimSuffix(name, ext)
	remUTF16 := limit - len(utf16.Encode([]rune(ext)))
	remBytes := limit - len(ext)
	cut := len(base)
	for i, r := range base {
		u16 := 1
		if r > 0xffff {
			u16 = 2
		}
		b := utf8.RuneLen(r)
		if remUTF16-u16 < 0 || remBytes-b < 0 {
			cut = i
			break
		}
		remUTF16 -= u16
		remBytes -= b
	}
	if cut == len(base) {
		return name
	}
	trimmed := strings.TrimRight(base[:cut], " .")
	if trimmed == "" {
		return "download" + ext
	}
	return trimmed + ext
}
