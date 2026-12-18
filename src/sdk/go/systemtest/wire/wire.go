// Package wire is the length-prefixed protobuf framing used between the
// runner and a runner extension over the inherited fd pair (fd 3 = requests,
// fd 4 = responses). It knows nothing about processes; it is generic over
// proto.Message so it serves both RunnerExtRequest and RunnerExtResponse.
//
// Wire format, per frame: uvarint(len(body)) || body.
package wire

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/proto"
)

// ProtocolVersion is the runner<->extension protocol version, checked during
// Describe.
const ProtocolVersion uint32 = 1

// MaxFrameSize bounds a single frame body (16 MiB).
const MaxFrameSize = 16 << 20

// WriteMsg marshals m and writes it as one frame (length prefix and body in a
// single Write, so frames from a single writer never interleave).
func WriteMsg(w io.Writer, m proto.Message) error {
	body, err := proto.Marshal(m)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if len(body) > MaxFrameSize {
		return fmt.Errorf("frame of %d bytes exceeds max %d", len(body), MaxFrameSize)
	}
	frame := binary.AppendUvarint(make([]byte, 0, binary.MaxVarintLen64+len(body)), uint64(len(body)))
	frame = append(frame, body...)
	if _, err := w.Write(frame); err != nil {
		return err
	}
	return nil
}

// ReadMsg reads one frame and unmarshals it into m. A clean EOF before any
// byte of the frame is returned as io.EOF; EOF mid-frame is
// io.ErrUnexpectedEOF.
func ReadMsg(r *bufio.Reader, m proto.Message) error {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		// ReadUvarint returns io.EOF only if no byte was read, and
		// io.ErrUnexpectedEOF if EOF hit mid-varint.
		return err
	}
	if n > MaxFrameSize {
		return fmt.Errorf("frame length %d exceeds max %d", n, MaxFrameSize)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		if errors.Is(err, io.EOF) {
			// ReadFull yields io.EOF only if zero bytes were read; the
			// length prefix already committed us to a body.
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	if err := proto.Unmarshal(body, m); err != nil {
		return fmt.Errorf("unmarshal: %w", err)
	}
	return nil
}
