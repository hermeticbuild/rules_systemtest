// Package imageupload is the testable core of the imageupload runner
// extension: it pushes the OCI image layouts named by a fixture's image inputs
// to a registry (by digest, idempotently) and rewrites those inputs to
// digest-pinned references.
package imageupload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"google.golang.org/protobuf/proto"

	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

// Config is the registry configuration, as written to registry.json by the
// systemtest bzlmod extension.
type Config struct {
	// URL is the registry endpoint as host[:port], without a scheme.
	URL string `json:"url"`
	// RepositoryPrefix is prepended to every pushed repository name.
	RepositoryPrefix string `json:"repository_prefix"`
	// Insecure allows plain-HTTP registries.
	Insecure bool `json:"insecure"`
}

// LoadConfig reads and validates a registry.json file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading registry config: %w", err)
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parsing registry config %s: %w", path, err)
	}
	if c.URL == "" {
		return nil, fmt.Errorf("registry config %s: empty url", path)
	}
	return &c, nil
}

// Uploader pushes image inputs.
type Uploader struct {
	// Config may be nil; Push then fails if there is anything to push.
	Config *Config
	// Resolve maps an rlocation path to a filesystem path.
	Resolve func(rlocation string) (string, error)
	// RemoteOptions are passed to every remote call (auth, transport, ctx).
	RemoteOptions []remote.Option
}

var unsafeRepoChars = regexp.MustCompile(`[^a-z0-9._/-]+`)

// repository returns the repository path for an image input.
func (u *Uploader) repository(fixture, key string) string {
	r := strings.ToLower(key)
	if fixture != "" {
		r = strings.ToLower(fixture) + "/" + r
	}
	if p := strings.Trim(u.Config.RepositoryPrefix, "/"); p != "" {
		r = p + "/" + r
	}
	return strings.Trim(unsafeRepoChars.ReplaceAllString(r, "-"), "/-.")
}

// Push pushes every image input of desc and returns a copy of desc with each
// image input rewritten to "<registry>/<repo>@sha256:<digest>". desc is not
// mutated. With no image inputs it returns desc unchanged.
func (u *Uploader) Push(ctx context.Context, desc *pb.FixtureDescription) (*pb.FixtureDescription, error) {
	if len(desc.GetImageInputs()) == 0 {
		return desc, nil
	}
	if u.Config == nil {
		return nil, errors.New("imageupload: fixture has image inputs but no registry is configured " +
			"(set one with systemtest.registry(...) in MODULE.bazel and pass --registry-config)")
	}
	out := proto.Clone(desc).(*pb.FixtureDescription)
	for _, key := range desc.GetImageInputs() {
		v, ok := desc.GetInputs()[key]
		if !ok || v.GetStr() == "" {
			return nil, fmt.Errorf("imageupload: image input %q has no layout path", key)
		}
		ref, err := u.pushOne(ctx, u.repository(desc.GetName(), key), v.GetStr())
		if err != nil {
			return nil, fmt.Errorf("imageupload: input %q: %w", key, err)
		}
		out.Inputs[key] = &pb.Value{Value: &pb.Value_Str{Str: ref}}
	}
	return out, nil
}

func (u *Uploader) pushOne(ctx context.Context, repo, rlocation string) (string, error) {
	dir, err := u.Resolve(rlocation)
	if err != nil {
		return "", err
	}
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		return "", fmt.Errorf("reading OCI layout %s: %w", dir, err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return "", err
	}

	// What to push: a layout with exactly one entry pushes that entry (image
	// or index); otherwise the layout's index itself is pushed.
	var (
		digest v1.Hash
		img    v1.Image
		sub    v1.ImageIndex
	)
	switch {
	case len(im.Manifests) == 1 && im.Manifests[0].MediaType.IsIndex():
		digest = im.Manifests[0].Digest
		sub, err = idx.ImageIndex(digest)
	case len(im.Manifests) == 1:
		digest = im.Manifests[0].Digest
		img, err = idx.Image(digest)
	case len(im.Manifests) > 1:
		if digest, err = idx.Digest(); err == nil {
			sub = idx
		}
	default:
		err = errors.New("OCI layout has no manifests")
	}
	if err != nil {
		return "", fmt.Errorf("selecting image from %s: %w", dir, err)
	}

	var nameOpts []name.Option
	if u.Config.Insecure {
		nameOpts = append(nameOpts, name.Insecure)
	}
	ref, err := name.NewDigest(fmt.Sprintf("%s/%s@%s", u.Config.URL, repo, digest), nameOpts...)
	if err != nil {
		return "", fmt.Errorf("building reference: %w", err)
	}
	opts := append([]remote.Option{remote.WithContext(ctx)}, u.RemoteOptions...)

	// HEAD first; PUT only when the registry says the digest is absent.
	_, err = remote.Head(ref, opts...)
	switch {
	case err == nil:
		// already present
	case isNotFound(err):
		if img != nil {
			err = remote.Write(ref, img, opts...)
		} else {
			err = remote.WriteIndex(ref, sub, opts...)
		}
		if err != nil {
			return "", fmt.Errorf("pushing %s: %w", ref, err)
		}
	default:
		return "", fmt.Errorf("checking %s: %w", ref, err)
	}
	return fmt.Sprintf("%s/%s@%s", u.Config.URL, repo, digest), nil
}

func isNotFound(err error) bool {
	var te *transport.Error
	return errors.As(err, &te) && te.StatusCode == http.StatusNotFound
}
