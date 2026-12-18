package imageupload

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"google.golang.org/protobuf/proto"

	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

type counter struct{ puts int }

func newRegistry(t *testing.T) (host string, c *counter) {
	t.Helper()
	c = &counter{}
	h := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			c.puts++
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), c
}

func writeLayout(t *testing.T) (dir, digest string) {
	t.Helper()
	img := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	img = mutate.ConfigMediaType(img, types.OCIConfigJSON)
	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	p, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.AppendImage(img); err != nil {
		t.Fatal(err)
	}
	return dir, d.String()
}

func desc(dir string) *pb.FixtureDescription {
	return &pb.FixtureDescription{
		Name:        "db",
		ImageInputs: []string{"image"},
		Inputs: map[string]*pb.Value{
			"image": {Value: &pb.Value_Str{Str: dir}},
			"other": {Value: &pb.Value_Str{Str: "keep"}},
		},
	}
}

func TestPushRewritesAndIsIdempotent(t *testing.T) {
	host, c := newRegistry(t)
	dir, digest := writeLayout(t)
	u := &Uploader{
		Config:  &Config{URL: host, RepositoryPrefix: "team/ci", Insecure: true},
		Resolve: func(s string) (string, error) { return s, nil },
	}
	in := desc(dir)
	orig := proto.Clone(in)

	out, err := u.Push(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	want := host + "/team/ci/db/image@" + digest
	if got := out.Inputs["image"].GetStr(); got != want {
		t.Errorf("rewritten ref = %q, want %q", got, want)
	}
	if out.Inputs["other"].GetStr() != "keep" {
		t.Errorf("non-image input was modified")
	}
	if !proto.Equal(in, orig) {
		t.Errorf("input description was mutated")
	}

	// (a) the digest exists in the registry.
	ref, err := name.NewDigest(want, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	desc1, err := remote.Head(ref)
	if err != nil {
		t.Fatalf("HEAD %s: %v", ref, err)
	}
	if desc1.Digest.String() != digest {
		t.Errorf("registry digest %s, want %s", desc1.Digest, digest)
	}

	// (c) idempotent: a second Pre finds it and issues no PUT.
	puts := c.puts
	if puts == 0 {
		t.Fatal("first push issued no PUTs")
	}
	out2, err := u.Push(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if c.puts != puts {
		t.Errorf("second push issued %d PUTs, want 0", c.puts-puts)
	}
	if !proto.Equal(out, out2) {
		t.Errorf("second push result differs")
	}
}

func TestNoImageInputsIsNoop(t *testing.T) {
	d := &pb.FixtureDescription{Name: "x", Inputs: map[string]*pb.Value{"a": {Value: &pb.Value_Str{Str: "b"}}}}
	for _, u := range []*Uploader{{}, {Config: &Config{URL: "unused"}}} {
		out, err := u.Push(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		if out != d {
			t.Errorf("expected description returned unchanged")
		}
	}
}

func TestMissingConfigWithImagesFails(t *testing.T) {
	dir, _ := writeLayout(t)
	u := &Uploader{Resolve: func(s string) (string, error) { return s, nil }}
	_, err := u.Push(context.Background(), desc(dir))
	if err == nil || !strings.Contains(err.Error(), "no registry is configured") {
		t.Fatalf("err = %v, want 'no registry is configured'", err)
	}
}

func TestMissingLayoutFails(t *testing.T) {
	host, _ := newRegistry(t)
	u := &Uploader{
		Config:  &Config{URL: host, Insecure: true},
		Resolve: func(s string) (string, error) { return s, nil },
	}
	if _, err := u.Push(context.Background(), desc(t.TempDir())); err == nil {
		t.Fatal("expected error for empty dir")
	}
}
