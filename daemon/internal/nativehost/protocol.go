package nativehost

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

const (
	HostName           = "com.velox.dlm"
	DefaultExtensionID = "jjdlcohoegcambfgdihjfgjkhlfejokk"
	Origin             = "chrome-extension://jjdlcohoegcambfgdihjfgjkhlfejokk/"
	Version            = "1.0.0"
	MaxMessageBytes    = 1 << 20
	DefaultPort        = 6888
	DefaultHost        = "127.0.0.1"
)

// Request is a framed native-messaging request from the Chrome extension.
type Request struct {
	Action string `json:"action"`
	Host   string `json:"host"`
	Port   int    `json:"port"`
}

// Response is a framed native-messaging response written to stdout.
type Response struct {
	OK      bool   `json:"ok"`
	Status  string `json:"status,omitempty"`
	Running *bool  `json:"running,omitempty"`
	URL     string `json:"url,omitempty"`
	Token   string `json:"token,omitempty"`
	PID     int    `json:"pid,omitempty"`
	Version string `json:"version,omitempty"`
	Host    string `json:"host,omitempty"`
	Error   string `json:"error,omitempty"`
	LogTail string `json:"logTail,omitempty"`
}

// ReadMessage reads one length-prefixed native messaging frame from r.
// A clean EOF while reading the length prefix is returned as io.EOF.
func ReadMessage(r io.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		if err == io.EOF {
			return nil, io.EOF
		}
		return nil, err
	}
	n := binary.NativeEndian.Uint32(lenBuf[:])
	if n == 0 || n > MaxMessageBytes {
		return nil, fmt.Errorf("invalid message length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		if err == io.EOF {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return buf, nil
}

// WriteMessage encodes v as JSON and writes it as a length-prefixed frame to w.
func WriteMessage(w io.Writer, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(payload) == 0 || len(payload) > MaxMessageBytes {
		return fmt.Errorf("invalid message length %d", len(payload))
	}
	var lenBuf [4]byte
	binary.NativeEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	_, err = w.Write(payload)
	return err
}
