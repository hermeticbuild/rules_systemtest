package backend

import (
	"context"
	"net"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

type fakePlugin struct {
	pb.UnimplementedCoordinatorPluginServer
}

func (fakePlugin) DescribePlugin(context.Context, *pb.Empty) (*pb.DescribeResponses, error) {
	return &pb.DescribeResponses{Responses: []*pb.DescribeResponse{{ImplId: "x", Version: "1"}}}, nil
}

func TestServeDescribePlugin(t *testing.T) {
	// The parent dir does not exist yet; Serve must create it.
	sock := filepath.Join(t.TempDir(), "sub", "p.sock")
	errc := make(chan error, 1)
	go func() { errc <- Serve(fakePlugin{}, sock) }()

	conn, err := grpc.NewClient("passthrough:///plugin",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewCoordinatorPluginClient(conn)

	// Mirror the coordinator: poll until the server is up.
	var resp *pb.DescribeResponses
	deadline := time.Now().Add(10 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		resp, err = client.DescribePlugin(ctx, &pb.Empty{})
		cancel()
		if err == nil {
			break
		}
		select {
		case e := <-errc:
			t.Fatalf("Serve exited early: %v", e)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("DescribePlugin never succeeded: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := resp.GetResponses(); len(got) != 1 || got[0].GetImplId() != "x" || got[0].GetVersion() != "1" {
		t.Fatalf("unexpected response: %v", resp)
	}
}

func TestParseMode(t *testing.T) {
	ok := []struct {
		args []string
		want Mode
	}{
		{[]string{"serve-runner-ext"}, Mode{RunnerExt: true}},
		{[]string{"--socket", "/x"}, Mode{Socket: "/x"}},
		{[]string{"--socket=/x"}, Mode{Socket: "/x"}},
		{[]string{"serve-backend", "--socket=/x"}, Mode{Socket: "/x"}},
		{[]string{"serve-backend", "--socket", "/x"}, Mode{Socket: "/x"}},
	}
	for _, c := range ok {
		got, err := ParseMode(c.args)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParseMode(%q) = %+v, %v; want %+v", c.args, got, err, c.want)
		}
	}
	for _, args := range [][]string{nil, {"--bogus"}, {"--socket"}, {"serve-backend"}} {
		if _, err := ParseMode(args); err == nil {
			t.Errorf("ParseMode(%q): want error", args)
		}
	}
}
