package protocol

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ControlHeader opens the control stream that a client establishes right
// after yamux starts. The server uses it to broadcast the list of phone
// connections waiting for approval; clients answer with approve/release.
const ControlHeader = "GOTUNNEL-CTRL/1"

const maxControlLine = 64 * 1024

// ControlApp is one phone connection group waiting for, or bound to, a client.
type ControlApp struct {
	IP      string `json:"ip"`
	Pending int    `json:"pending"`
	Waiting int    `json:"waiting"` // seconds since the first pending request
	BoundTo string `json:"bound_to,omitempty"`
}

// ControlMessage is a line of JSON on the control stream.
type ControlMessage struct {
	Type string       `json:"type"` // "state", "approve", "release"
	Apps []ControlApp `json:"apps,omitempty"`
	ID   string       `json:"id,omitempty"` // app key (source IP)
}

// WriteControlHeader opens a control stream.
func WriteControlHeader(w io.Writer) error {
	_, err := io.WriteString(w, ControlHeader+"\n")
	return err
}

// ReadControlHeader verifies the first line of a control stream.
func ReadControlHeader(r *bufio.Reader) error {
	line, err := r.ReadString('\n')
	if err != nil {
		return err
	}
	if line != ControlHeader+"\n" {
		return fmt.Errorf("protocol: invalid control header %q", line)
	}
	return nil
}

// WriteControl writes one newline-terminated JSON message.
func WriteControl(w io.Writer, msg ControlMessage) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(b) > maxControlLine {
		return errors.New("protocol: control message too large")
	}
	_, err = io.WriteString(w, string(b)+"\n")
	return err
}

// ReadControl reads one newline-terminated JSON message.
func ReadControl(r *bufio.Reader) (ControlMessage, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return ControlMessage{}, err
	}
	if len(line) > maxControlLine {
		return ControlMessage{}, errors.New("protocol: control message too large")
	}
	var msg ControlMessage
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return ControlMessage{}, fmt.Errorf("protocol: malformed control message: %w", err)
	}
	return msg, nil
}
