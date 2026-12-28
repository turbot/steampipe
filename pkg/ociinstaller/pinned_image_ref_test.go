package ociinstaller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/turbot/pipe-fittings/v2/ociinstaller"
	"github.com/turbot/steampipe/v2/pkg/constants"
)

var manifestDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// TestImageRefsArePinnedByDigest checks that InstallDB and InstallFdw download their images by the
// manifest digests in pkg/constants/db.go, not by the tags alone
func TestImageRefsArePinnedByDigest(t *testing.T) {
	tests := []struct {
		name   string
		ref    *ociinstaller.ImageRef
		tagRef string
		digest string
	}{
		{"db", dbImageRef(), constants.PostgresImageRef, constants.PostgresImageDigest},
		{"fdw", fdwImageRef(), constants.FdwImageRef, constants.FdwImageDigest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !manifestDigestPattern.MatchString(tt.digest) {
				t.Fatalf("the %s digest %q is not sha256:<64 lowercase hex digits>", tt.name, tt.digest)
			}
			if err := tt.ref.Validate(); err != nil {
				t.Fatalf("the %s ref is invalid: %s", tt.name, err)
			}
			if !tt.ref.IsDigest() {
				t.Fatalf("the %s ref %q is not pinned by a digest", tt.name, tt.ref.RequestedRef)
			}
			if got := tt.ref.Digest(); got != tt.digest {
				t.Fatalf("the %s ref pins %q, want %q", tt.name, got, tt.digest)
			}
			// the image is still fetched from the same repository
			if got, want := tt.ref.ActualImageRef(), tt.tagRef+"@"+tt.digest; got != want {
				t.Fatalf("the %s ref resolves to %q, want %q", tt.name, got, want)
			}
		})
	}
}

func TestCheckPinnedVersion(t *testing.T) {
	ref := pinnedImageRef(constants.FdwImageRef, constants.FdwImageDigest)
	if err := checkPinnedVersion(ref, constants.FdwVersion, constants.FdwVersion); err != nil {
		t.Fatalf("the expected version was refused: %s", err)
	}
	err := checkPinnedVersion(ref, "2.2.9", constants.FdwVersion)
	if err == nil {
		t.Fatal("an image of another version was accepted")
	}
	for _, want := range []string{ref.RequestedRef, "2.2.9", constants.FdwVersion} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not name %q", err, want)
		}
	}
}

// imageCase is one of the two images steampipe installs, with what it takes to fake and download it
type imageCase struct {
	name      string
	repo      string
	imageType ociinstaller.ImageType
	tag       string
	// pinned is the ref the installer downloads
	pinned func() *ociinstaller.ImageRef
	tagRef string
	// digest is the manifest digest this release pins the image to
	digest string
	config func(version string) string
	// download runs the installer's own downloader, returning the digest and version of what it downloaded
	download func(ctx context.Context, ref *ociinstaller.ImageRef, dest string) (string, string, error)
}

var imageCases = []imageCase{
	{
		name:      "db",
		repo:      "turbot/steampipe/db",
		imageType: ImageTypeDatabase,
		tag:       constants.PostgresImageRef[strings.LastIndex(constants.PostgresImageRef, ":")+1:],
		pinned:    dbImageRef,
		tagRef:    constants.PostgresImageRef,
		digest:    constants.PostgresImageDigest,
		// the config the published database image carries
		config: func(version string) string {
			return fmt.Sprintf(`{ "schemaVersion": "2020-11-18", "db": { "name": "db", "organization": "turbot", "version": %q, "dbVersion": %q } }`, version, version)
		},
		download: func(ctx context.Context, ref *ociinstaller.ImageRef, dest string) (string, string, error) {
			image, err := newDbDownloader().Download(ctx, ref, ImageTypeDatabase, dest)
			if err != nil {
				return "", "", err
			}
			return image.OCIDescriptor.Digest.String(), image.Config.Database.Version, nil
		},
	},
	{
		name:      "fdw",
		repo:      "turbot/steampipe/fdw",
		imageType: ImageTypeFdw,
		tag:       constants.FdwVersion,
		pinned:    fdwImageRef,
		tagRef:    constants.FdwImageRef,
		digest:    constants.FdwImageDigest,
		// the config the published FDW image carries
		config: func(version string) string {
			return fmt.Sprintf(`{ "schemaVersion": "2020-11-18", "fdw": { "name": "fdw", "organization": "turbot", "version": %q } }`, version)
		},
		download: func(ctx context.Context, ref *ociinstaller.ImageRef, dest string) (string, string, error) {
			image, err := newFdwDownloader().Download(ctx, ref, ImageTypeFdw, dest)
			if err != nil {
				return "", "", err
			}
			return image.OCIDescriptor.Digest.String(), image.Config.Fdw.Version, nil
		},
	},
}

// TestDownloadRefusesAnImagePushedUnderTheReleaseTag replays the attack: someone who can write to the registry
// package pushes a different image under the tag of the release's database or FDW version. The download
// InstallDB and InstallFdw make must not take it: the image they download is the one pinned by digest.
func TestDownloadRefusesAnImagePushedUnderTheReleaseTag(t *testing.T) {
	for _, tc := range imageCases {
		t.Run(tc.name, func(t *testing.T) {
			registry := newFakeRegistry(t, tc.repo)
			// the registry holds only the image pushed under the tag: never the pinned one
			replaced := newFakeImage(t, tc.imageType, tc.config(tc.tag), "replaced")
			registry.push(replaced, tc.tag)

			ref := registry.refFor(t, tc.pinned())
			downloaded, _, err := tc.download(context.Background(), ref, t.TempDir())
			if err == nil {
				t.Fatalf("downloaded %s from %s: the image pushed under tag %s was taken", downloaded, ref.RequestedRef, tc.tag)
			}
			// refused because the registry has no image of the pinned digest, not for any other reason
			if !strings.Contains(err.Error(), "image digest "+tc.digest+" was not found") {
				t.Fatalf("the download failed for another reason than the pinned digest %s: %s", tc.digest, err)
			}
			registry.assertNeverServed(t, replaced, tc.tag)
		})
	}
}

// TestDownloadTakesThePinnedImageWhenItsTagHasMoved checks the pinned ref still installs its own image, and only
// that, when the registry has it and the tag now points at another one
func TestDownloadTakesThePinnedImageWhenItsTagHasMoved(t *testing.T) {
	for _, tc := range imageCases {
		t.Run(tc.name, func(t *testing.T) {
			registry := newFakeRegistry(t, tc.repo)
			genuine := newFakeImage(t, tc.imageType, tc.config(tc.tag), "genuine")
			registry.push(genuine, "")
			replaced := newFakeImage(t, tc.imageType, tc.config(tc.tag), "replaced")
			registry.push(replaced, tc.tag)

			// the ref the installer builds, for the genuine image's digest
			ref := registry.refFor(t, pinnedImageRef(tc.tagRef, genuine.digest))
			downloaded, version, err := tc.download(context.Background(), ref, t.TempDir())
			if err != nil {
				t.Fatalf("the pinned image did not download: %s", err)
			}
			if downloaded != genuine.digest {
				t.Fatalf("downloaded %s, want the pinned %s", downloaded, genuine.digest)
			}
			// the installer checks this version against the one the release expects
			if version != tc.tag {
				t.Fatalf("read version %q from the image's config, want %q", version, tc.tag)
			}
			registry.assertNeverServed(t, replaced, tc.tag)
		})
	}
}

// fakeImage is an image as a registry holds it: a manifest, its digest and its blobs
type fakeImage struct {
	manifest []byte
	digest   string
	blobs    map[string][]byte
}

// newFakeImage builds an image of the given type with the layers its downloader needs, each layer's
// content starting with `marker`
func newFakeImage(t *testing.T, imageType ociinstaller.ImageType, config string, marker string) fakeImage {
	t.Helper()
	mediaTypes, err := SteampipeMediaTypeProvider{}.MediaTypeForPlatform(imageType)
	if err != nil {
		t.Fatal(err)
	}
	if imageType == ImageTypeFdw {
		mediaTypes = append(mediaTypes, MediaTypeFdwControlLayer, MediaTypeFdwSqlLayer)
	}

	img := fakeImage{blobs: map[string][]byte{}}
	describe := func(mediaType string, data []byte, title string) ocispec.Descriptor {
		d := digest.FromBytes(data)
		img.blobs[d.String()] = data
		desc := ocispec.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(data))}
		if title != "" {
			desc.Annotations = map[string]string{ocispec.AnnotationTitle: title}
		}
		return desc
	}
	manifest := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		// the marker keeps two images' configs apart, so neither shares a blob with the other
		Config: describe(ociinstaller.MediaTypeConfig(), []byte(strings.Replace(config, "{", fmt.Sprintf(`{ "marker": %q,`, marker), 1)), ""),
	}
	for i, mediaType := range mediaTypes {
		content := []byte(fmt.Sprintf("%s %s layer %d", marker, mediaType, i))
		manifest.Layers = append(manifest.Layers, describe(mediaType, content, fmt.Sprintf("%s-layer-%d", marker, i)))
	}
	if img.manifest, err = json.Marshal(manifest); err != nil {
		t.Fatal(err)
	}
	img.digest = fmt.Sprintf("sha256:%x", sha256.Sum256(img.manifest))
	return img
}

// fakeRegistryHost is the registry host refs name in these tests. The test server's certificate is for it, and
// connections to it reach the test server. A ref naming a port (127.0.0.1:<port>/...) would not do: a tag ref
// with a port in it does not parse.
const fakeRegistryHost = "example.com"

// fakeRegistry is an OCI registry, over TLS, holding images of one repository; it records what it is asked for
type fakeRegistry struct {
	server    *httptest.Server
	repo      string
	manifests map[string][]byte
	blobs     map[string][]byte

	mu       sync.Mutex
	requests []string
}

func newFakeRegistry(t *testing.T, repo string) *fakeRegistry {
	t.Helper()
	r := &fakeRegistry{repo: repo, manifests: map[string][]byte{}, blobs: map[string][]byte{}}
	r.server = httptest.NewTLSServer(http.HandlerFunc(r.handle))
	t.Cleanup(r.server.Close)

	// the downloader talks https through http.DefaultTransport: for the test, send what it sends to
	// fakeRegistryHost to this server, with no proxy, and trust the server's certificate
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatal("http.DefaultTransport is not an *http.Transport")
	}
	previousTLS, previousDial, previousProxy := transport.TLSClientConfig, transport.DialContext, transport.Proxy
	serverAddr := r.server.Listener.Addr().String()
	dialer := &net.Dialer{}
	transport.TLSClientConfig = r.server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != fakeRegistryHost+":443" {
			return nil, fmt.Errorf("the test registry dials only %s, not %s", fakeRegistryHost, address)
		}
		return dialer.DialContext(ctx, network, serverAddr)
	}
	t.Cleanup(func() {
		transport.TLSClientConfig, transport.DialContext, transport.Proxy = previousTLS, previousDial, previousProxy
		transport.CloseIdleConnections()
	})
	// no credentials from the machine's own docker config
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	return r
}

// push adds the image, known by its digest and, when tag is not empty, by the tag too
func (r *fakeRegistry) push(img fakeImage, tag string) {
	r.manifests[img.digest] = img.manifest
	if tag != "" {
		r.manifests[tag] = img.manifest
	}
	for d, b := range img.blobs {
		r.blobs[d] = b
	}
}

// refFor returns ref with its registry swapped for this one
func (r *fakeRegistry) refFor(t *testing.T, ref *ociinstaller.ImageRef) *ociinstaller.ImageRef {
	t.Helper()
	const registry = "ghcr.io/"
	if !strings.HasPrefix(ref.RequestedRef, registry+r.repo) {
		t.Fatalf("ref %q is not in %s%s", ref.RequestedRef, registry, r.repo)
	}
	return ociinstaller.NewImageRef(fakeRegistryHost + "/" + strings.TrimPrefix(ref.RequestedRef, registry))
}

// assertNeverServed fails the test if the registry was asked for the image by its tag, or served its manifest or a blob of it
func (r *fakeRegistry) assertNeverServed(t *testing.T, img fakeImage, tag string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, path := range r.requests {
		ref := path[strings.LastIndex(path, "/")+1:]
		if ref == tag {
			t.Fatalf("the registry was asked for tag %s (%s)", tag, path)
		}
		if ref == img.digest {
			t.Fatalf("the registry was asked for the image pushed under the tag (%s)", path)
		}
		if _, ok := img.blobs[ref]; ok {
			t.Fatalf("the registry served a blob of the image pushed under the tag (%s)", path)
		}
	}
}

func (r *fakeRegistry) handle(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests = append(r.requests, req.URL.Path)
	r.mu.Unlock()

	prefix := "/v2/" + r.repo
	var content []byte
	var found bool
	switch {
	case req.URL.Path == "/v2/" || req.URL.Path == "/v2":
		w.WriteHeader(http.StatusOK)
		return
	case strings.HasPrefix(req.URL.Path, prefix+"/manifests/"):
		content, found = r.manifests[strings.TrimPrefix(req.URL.Path, prefix+"/manifests/")]
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
	case strings.HasPrefix(req.URL.Path, prefix+"/blobs/"):
		content, found = r.blobs[strings.TrimPrefix(req.URL.Path, prefix+"/blobs/")]
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if !found {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`))
		return
	}
	w.Header().Set("Docker-Content-Digest", digest.FromBytes(content).String())
	w.Header().Set("Content-Length", fmt.Sprint(len(content)))
	if req.Method != http.MethodHead {
		_, _ = w.Write(content)
	}
}
