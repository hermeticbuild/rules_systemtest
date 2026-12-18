package ext

import (
	"context"
	"errors"
	"io"
	"testing"

	"bufio"
	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/wire"
)

type fake struct{ endErr error }

func (fake) Describe(context.Context) (Description, error) {
	return Description{Name: "fake", Version: "1", Consumes: []string{"a/v1"}}, nil
}
func (fake) Pre(_ context.Context, fx *pb.FixtureDescription) (*pb.FixtureDescription, error) {
	fx.StartupTimeoutSeconds = 7
	return fx, nil
}
func (fake) Begin(_ context.Context, a *BeginArgs) (*BeginResult, error) {
	return &BeginResult{
		Env:        map[string]string{"DIR": a.UndeclaredOutputsDir},
		ArgvPrefix: []string{"wrap"},
		Endpoints:  []*pb.ResolvedEndpoint{{FixtureName: "f", Port: uint32(len(a.Leases))}},
	}, nil
}
func (f fake) End(context.Context, *EndArgs) error { return f.endErr }

func roundTrip(t *testing.T, e Extension, reqs ...*pb.RunnerExtRequest) []*pb.RunnerExtResponse {
	t.Helper()
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- serve(context.Background(), e, reqR, respW); respW.Close() }()
	br := bufio.NewReader(respR)
	var out []*pb.RunnerExtResponse
	for _, r := range reqs {
		if err := wire.WriteMsg(reqW, r); err != nil {
			t.Fatal(err)
		}
		resp := &pb.RunnerExtResponse{}
		if err := wire.ReadMsg(br, resp); err != nil {
			t.Fatal(err)
		}
		out = append(out, resp)
	}
	reqW.Close() // EOF => clean exit
	if err := <-done; err != nil {
		t.Fatalf("serve returned %v on EOF", err)
	}
	return out
}

func TestServe(t *testing.T) {
	rs := roundTrip(t, fake{},
		&pb.RunnerExtRequest{RequestId: 1, Body: &pb.RunnerExtRequest_Describe{
			Describe: &pb.DescribeExtRequest{ProtocolVersion: wire.ProtocolVersion}}},
		&pb.RunnerExtRequest{RequestId: 2, Body: &pb.RunnerExtRequest_Pre{
			Pre: &pb.PreExtRequest{Fixture: &pb.FixtureDescription{}}}},
		&pb.RunnerExtRequest{RequestId: 3, Body: &pb.RunnerExtRequest_Begin{
			Begin: &pb.BeginExtRequest{UndeclaredOutputsDir: "/x", Leases: []*pb.FixtureLease{{FixtureName: "f"}}}}},
		&pb.RunnerExtRequest{RequestId: 4, Body: &pb.RunnerExtRequest_End{End: &pb.EndExtRequest{}}},
	)
	for i, r := range rs {
		if r.GetRequestId() != uint64(i+1) || r.GetError() != nil {
			t.Fatalf("resp %d: %v", i, r)
		}
	}
	if d := rs[0].GetDescribe(); d.GetName() != "fake" || d.GetProtocolVersion() != 1 || len(d.GetConsumes()) != 1 {
		t.Fatalf("describe: %v", d)
	}
	if rs[1].GetPre().GetFixture().GetStartupTimeoutSeconds() != 7 {
		t.Fatalf("pre: %v", rs[1])
	}
	b := rs[2].GetBegin()
	if b.GetEnv()["DIR"] != "/x" || b.GetArgvPrefix()[0] != "wrap" || b.GetEndpoints()[0].GetPort() != 1 {
		t.Fatalf("begin: %v", b)
	}
	if rs[3].GetEnd() == nil {
		t.Fatalf("end: %v", rs[3])
	}
}

func TestErrorsAndVersion(t *testing.T) {
	rs := roundTrip(t, fake{endErr: errors.New("boom")},
		&pb.RunnerExtRequest{RequestId: 9, Body: &pb.RunnerExtRequest_Describe{
			Describe: &pb.DescribeExtRequest{ProtocolVersion: 99}}},
		&pb.RunnerExtRequest{RequestId: 10, Body: &pb.RunnerExtRequest_End{End: &pb.EndExtRequest{}}},
	)
	if rs[0].GetRequestId() != 9 || rs[0].GetError() == nil || rs[0].GetBody() != nil {
		t.Fatalf("want version error, got %v", rs[0])
	}
	if rs[1].GetError().GetMessage() != "boom" || rs[1].GetRequestId() != 10 {
		t.Fatalf("want boom, got %v", rs[1])
	}
}
