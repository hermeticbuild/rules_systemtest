package wire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

func TestRoundTripOverPipe(t *testing.T) {
	pr, pw := io.Pipe()
	req := &systemtestpb.RunnerExtRequest{
		RequestId: 7,
		Body: &systemtestpb.RunnerExtRequest_Begin{Begin: &systemtestpb.BeginExtRequest{
			UndeclaredOutputsDir: "/tmp/x",
			Leases:               []*systemtestpb.FixtureLease{{FixtureName: "redis"}},
		}},
	}
	resp := &systemtestpb.RunnerExtResponse{
		RequestId: 7,
		Body: &systemtestpb.RunnerExtResponse_Describe{Describe: &systemtestpb.DescribeExtResponse{
			Name: "e", ProtocolVersion: ProtocolVersion, Consumes: []string{"a/v1"},
		}},
	}
	go func() {
		defer pw.Close()
		if err := WriteMsg(pw, req); err != nil {
			t.Error(err)
		}
		if err := WriteMsg(pw, resp); err != nil {
			t.Error(err)
		}
	}()
	br := bufio.NewReader(pr)
	gotReq := &systemtestpb.RunnerExtRequest{}
	if err := ReadMsg(br, gotReq); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(req, gotReq) {
		t.Fatalf("request mismatch: %v vs %v", req, gotReq)
	}
	gotResp := &systemtestpb.RunnerExtResponse{}
	if err := ReadMsg(br, gotResp); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(resp, gotResp) {
		t.Fatalf("response mismatch: %v vs %v", resp, gotResp)
	}
	// Writer closed after the last frame: clean EOF.
	if err := ReadMsg(br, &systemtestpb.RunnerExtResponse{}); err != io.EOF {
		t.Fatalf("want io.EOF, got %v", err)
	}
}

func TestOversizedLengthRejected(t *testing.T) {
	buf := binary.AppendUvarint(nil, MaxFrameSize+1)
	err := ReadMsg(bufio.NewReader(bytes.NewReader(buf)), &systemtestpb.RunnerExtRequest{})
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("want size error, got %v", err)
	}
}

func TestTornFrame(t *testing.T) {
	// Length says 10 bytes, only 3 follow.
	buf := append(binary.AppendUvarint(nil, 10), 1, 2, 3)
	err := ReadMsg(bufio.NewReader(bytes.NewReader(buf)), &systemtestpb.RunnerExtRequest{})
	if err != io.ErrUnexpectedEOF {
		t.Fatalf("want ErrUnexpectedEOF, got %v", err)
	}
	// Length prefix present, body entirely missing.
	err = ReadMsg(bufio.NewReader(bytes.NewReader(binary.AppendUvarint(nil, 5))), &systemtestpb.RunnerExtRequest{})
	if err != io.ErrUnexpectedEOF {
		t.Fatalf("want ErrUnexpectedEOF for missing body, got %v", err)
	}
}

func TestEmptyStreamIsEOF(t *testing.T) {
	if err := ReadMsg(bufio.NewReader(bytes.NewReader(nil)), &systemtestpb.RunnerExtRequest{}); err != io.EOF {
		t.Fatalf("want io.EOF, got %v", err)
	}
}

// Golden bytes shared with the Rust SDK (systemtest-sdk lib.rs tests): both
// implementations must produce exactly these frames.
func TestGoldenFrames(t *testing.T) {
	req := &systemtestpb.RunnerExtRequest{
		RequestId: 7,
		Body: &systemtestpb.RunnerExtRequest_Describe{
			Describe: &systemtestpb.DescribeExtRequest{ProtocolVersion: 1}},
	}
	var buf bytes.Buffer
	if err := WriteMsg(&buf, req); err != nil {
		t.Fatal(err)
	}
	want := []byte{0x06, 0x08, 0x07, 0x12, 0x02, 0x08, 0x01}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("got % x, want % x", buf.Bytes(), want)
	}
	buf.Reset()
	big := &systemtestpb.DescribeExtResponse{Name: string(bytes.Repeat([]byte("a"), 300))}
	if err := WriteMsg(&buf, big); err != nil {
		t.Fatal(err)
	}
	if b := buf.Bytes(); b[0] != 0xaf || b[1] != 0x02 || len(b) != 2+303 {
		t.Fatalf("multibyte prefix: % x len %d", b[:2], len(b))
	}
}
