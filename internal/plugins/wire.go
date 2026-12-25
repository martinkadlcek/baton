package plugins

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// The conversation on a slot's socket. The slot says hello once it runs (systemd starts it only when everything of
// the program before is gone), Baton sends one start message (length, JSON) and the plugin's files,
// the slot prepares the program and answers with a frame, Baton sends goByte, and from then on Baton's bytes
// are the program's standard input and the slot's frames carry its standard output.

// Start tells a slot what to run. It holds the plugin's keys, so it goes over the socket only: never an
// argument, a file or a log.
type Start struct {
	// Key names the installation; a slot that holds another one's files removes them first.
	Key    string `json:"key"`
	Source Source `json:"source"`
	// Command is the manifest's; for a package its first word is the package.
	Command []string `json:"command"`
	// Env are the plugin's keys, NAME=value.
	Env []string `json:"env,omitempty"`
	// Install fetches a package (npm, PyPI). Without it a slot only runs what it installed under Key before.
	Install bool `json:"install,omitempty"`
	// Once runs a program that gets Input as its whole standard input and ends by itself.
	Once  bool   `json:"once,omitempty"`
	Input []byte `json:"input,omitempty"`
	// FilesSize is the length of the tar archive that follows (git sources).
	FilesSize int64 `json:"files_size,omitempty"`
}

const (
	goByte   = 'G'
	maxStart = 1 << 20
	maxFrame = 64 << 10
	// noExitCode is the exit code of a program that was ended.
	noExitCode = 255
	// frames from the slot
	frameHello = 'H' // the slot is free and listens
	frameReady = 'R' // prepared; waits for goByte
	frameError = 'E' // could not start; the payload says why
	frameOut   = 'O' // standard output
	frameExit  = 'X' // the program ended; the payload is its exit code (one byte, 255 = none) and the end of its standard error
)

func writeStart(w io.Writer, s Start, files io.Reader) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if len(b) > maxStart {
		return errors.New("plugin start message too large")
	}
	if _, err := w.Write(binary.BigEndian.AppendUint32(nil, uint32(len(b)))); err != nil { //nolint:gosec // bounded above
		return err
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	if s.FilesSize > 0 {
		if _, err := io.CopyN(w, files, s.FilesSize); err != nil {
			return fmt.Errorf("send plugin files: %w", err)
		}
	}
	return nil
}

func readStart(r io.Reader) (Start, error) {
	var s Start
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return s, err
	}
	l := binary.BigEndian.Uint32(n[:])
	if l > maxStart {
		return s, errors.New("start message too large")
	}
	b := make([]byte, l)
	if _, err := io.ReadFull(r, b); err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, errors.New("start message: not JSON") // never quotes the message: it holds keys
	}
	if s.Key == "" || len(s.Command) == 0 || s.FilesSize < 0 || s.FilesSize > MaxPackage+MaxFiles*2048 {
		return s, errors.New("start message: incomplete")
	}
	return s, nil
}

func writeFrame(w io.Writer, kind byte, p []byte) error {
	b := make([]byte, 0, 5+len(p))
	b = append(b, kind)
	b = binary.BigEndian.AppendUint32(b, uint32(len(p))) //nolint:gosec // callers send at most maxFrame
	_, err := w.Write(append(b, p...))
	return err
}

func readFrame(r io.Reader) (kind byte, p []byte, err error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > maxFrame {
		return 0, nil, errors.New("plugin slot: frame too large")
	}
	p = make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	return h[0], p, nil
}
