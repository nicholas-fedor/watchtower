package digest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/rs/zerolog"

	dockerContainer "github.com/moby/moby/api/types/container"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/meta"
	"github.com/nicholas-fedor/watchtower/internal/registry/auth"
	"github.com/nicholas-fedor/watchtower/internal/registry/ratelimit"
)

// Repository reads manifests, referrers and blobs from the registry repository
// of an image.
//
// It authenticates on its first read, and its reads share that token. Each
// read takes the registry's rate-limit slot for its own duration. A Repository
// is not safe for concurrent use.
type Repository struct {
	// log is the process logger.
	log *zerolog.Logger
	// session is the scan's registry session.
	session *auth.Session
	// lookup holds the client and the rate-limit key that the repository's
	// reads share. It is nil until the first read.
	lookup *digestLookup
	// base is the repository's URL, whose path ends with the repository name.
	// It is nil until the first read.
	base *url.URL
	// image is the image reference whose repository is read.
	image string
	// registryAuth is the base64-encoded registry credentials, or empty.
	registryAuth string
	// token is the Authorization header value, or empty when none is sent.
	token string
}

// reply is the response to one repository read.
type reply struct {
	// header holds the response headers.
	header http.Header
	// served is the URL that answered, which differs from the requested one
	// after a redirect.
	served *url.URL
	// body is the response body of a 200.
	body []byte
	// status is the response status. Zero when no response arrived.
	status int
}

// Errors for repository reads.
var (
	// ErrNotFound indicates that the registry has no manifest, referrers list
	// or blob for the requested reference.
	ErrNotFound = errors.New("not found in registry")
	// errRepositoryRequestFailed indicates a repository read whose response
	// could not be used.
	errRepositoryRequestFailed = errors.New("registry request failed")
	// errDigestMismatch indicates content whose digest differs from the digest
	// it was requested by.
	errDigestMismatch = errors.New("registry content does not match its digest")
	// errInvalidDigest indicates a reference that must be a digest and is not
	// one this build can compute.
	errInvalidDigest = errors.New("invalid or unsupported digest")
)

// maxReferrerPages bounds how many pages of a referrers list are read.
const maxReferrerPages = 10

// NewRepository returns a reader for the registry repository of an image.
//
// The registry is not contacted until the first read, which authenticates.
//
// Parameters:
//   - log: Logger.
//   - image: Image reference whose repository is read.
//   - registryAuth: Base64-encoded registry credentials.
//   - session: The scan's registry session. Must not be nil.
//
// Returns:
//   - *Repository: The repository.
func NewRepository(log *zerolog.Logger, image, registryAuth string, session *auth.Session) *Repository {
	return &Repository{
		log:          log,
		session:      session,
		lookup:       nil,
		base:         nil,
		image:        image,
		registryAuth: registryAuth,
		token:        "",
	}
}

// Manifest returns the manifest a tag or digest names.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - reference: Tag or digest of the manifest.
//
// Returns:
//   - []byte: The manifest's bytes, of at most 1 MiB.
//   - error: [ErrNotFound] when the registry has no such manifest. Any other
//     failed read returns another error, as do a digest that cannot be parsed
//     and bytes that do not match a digest reference.
func (r *Repository) Manifest(ctx context.Context, reference string) ([]byte, error) {
	expected, err := referenceDigest(reference)
	if err != nil {
		return nil, err
	}

	err = r.open(ctx)
	if err != nil {
		return nil, err
	}

	got, err := r.get(ctx, r.resource("/manifests/"+reference), manifestAccept, maxManifestSize)
	if err != nil {
		return nil, err
	}

	// A tag has no digest to compare the content with.
	if expected != "" {
		err = verifyContent(expected, got.body)
		if err != nil {
			return nil, err
		}
	}

	return got.body, nil
}

// Referrers lists the manifests whose subject is a digest.
//
// It follows the list's pages while they stay on the first page's origin, up
// to 10 pages.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - subject: Digest of the manifest the listed manifests refer to.
//
// Returns:
//   - []ocispec.Descriptor: Descriptors of the referring manifests.
//   - error: [ErrNotFound] when the registry does not serve the referrers API.
//     Any other failed read returns another error.
func (r *Repository) Referrers(ctx context.Context, subject string) ([]ocispec.Descriptor, error) {
	err := r.open(ctx)
	if err != nil {
		return nil, err
	}

	var referrers []ocispec.Descriptor

	page := r.resource("/referrers/" + subject)

	for number := range maxReferrerPages {
		got, err := r.get(ctx, page, ocispec.MediaTypeImageIndex, maxManifestSize)

		// A registry without the referrers API can answer the first request
		// with a 400 or a 406 instead of a 404, or with a 200 for something
		// other than an image index.
		if number == 0 {
			mediaType, _, _ := mime.ParseMediaType(got.header.Get("Content-Type"))
			if got.status == http.StatusBadRequest || got.status == http.StatusNotAcceptable ||
				(err == nil && mediaType != ocispec.MediaTypeImageIndex) {
				return nil, fmt.Errorf("%w: referrers API on %s", ErrNotFound, page.Host)
			}
		}

		if err != nil {
			return nil, err
		}

		var index ocispec.Index

		err = json.Unmarshal(got.body, &index)
		if err != nil {
			return nil, fmt.Errorf("%w: referrers list: %w", errRepositoryRequestFailed, err)
		}

		referrers = append(referrers, index.Manifests...)

		// A relative link resolves against the URL that served the page, which
		// a redirect can move away from the requested one. The list ends at a
		// link to another origin than the requested page's, since the token
		// belongs to that origin. It also ends at a link that is not a URL or
		// that leads back to the same page.
		next, _ := got.served.Parse(nextPage(got.header.Get("Link")))
		if next == nil || next.String() == page.String() || next.String() == got.served.String() ||
			!sameOrigin(page.String(), next.String()) {
			break
		}

		page = next
	}

	return referrers, nil
}

// Blob returns the blob a digest names.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - blob: Digest of the blob.
//   - limit: Largest accepted blob size in bytes.
//
// Returns:
//   - []byte: The blob's bytes.
//   - error: [ErrNotFound] when the registry has no such blob. Another error
//     reports any other failed read, a reference that is not a digest, or
//     bytes that are over the limit or do not match the digest.
func (r *Repository) Blob(ctx context.Context, blob string, limit int64) ([]byte, error) {
	expected, err := referenceDigest(blob)
	if err != nil {
		return nil, err
	}

	if expected == "" {
		return nil, fmt.Errorf("%w: %q", errInvalidDigest, blob)
	}

	err = r.open(ctx)
	if err != nil {
		return nil, err
	}

	got, err := r.get(ctx, r.resource("/blobs/"+blob), "", limit)
	if err != nil {
		return nil, err
	}

	err = verifyContent(expected, got.body)
	if err != nil {
		return nil, err
	}

	return got.body, nil
}

// resource returns the URL of a resource of the repository on the host that
// currently serves it.
//
// Parameters:
//   - suffix: Path of the resource below the repository's URL.
//
// Returns:
//   - *url.URL: The resource's URL.
func (r *Repository) resource(suffix string) *url.URL {
	target := *r.base
	target.Path += suffix

	return &target
}

// open authenticates to the repository before its first read.
//
// Parameters:
//   - ctx: Context for the token request and the wait for the rate-limit
//     slot.
//
// Returns:
//   - error: Non-nil if the repository's URL cannot be built or the token
//     request fails. A later read tries again.
func (r *Repository) open(ctx context.Context) error {
	if r.lookup != nil {
		return nil
	}

	// The registry client addresses a repository through a container's
	// image, which is all this container has. Without a tag or mirror
	// endpoints, the lookup addresses that reference on the canonical
	// registry.
	target := container.NewContainer(r.log, &dockerContainer.InspectResponse{
		Config: &dockerContainer.Config{Image: r.image},
	}, nil)

	lookup, release, err := newDigestLookup(r.log, ctx, target, r.registryAuth, r.session, "", nil)
	if err != nil {
		return err
	}
	defer release()

	resolved, err := lookup.resolve(ctx, &lookup.endpoints[0])
	if err != nil {
		return err
	}

	// A manifest URL's path is /v2/<name>/manifests/<reference>. The last
	// separator is the real one for a name that contains "/manifests/" itself.
	path, _, ok := strings.CutLast(resolved.parsedURL.Path, "/manifests/")
	if !ok {
		return fmt.Errorf("%w: %s", errFailedBuildManifestURL, resolved.url)
	}

	base := *resolved.parsedURL
	base.Path = path
	base.RawPath = ""
	base.RawQuery = ""

	r.lookup, r.base, r.token = lookup, &base, resolved.token

	return nil
}

// get reads one URL of the repository.
//
// The read takes the registry's rate-limit slot, which for an anonymous
// registry admits one holder, and frees it when it ends. A 401 or 404 from the
// host the registry's challenge redirected to is retried on the registry's own
// host. That host then serves the URL and the repository's later reads.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - target: URL to read. It is moved to the registry's own host when that
//     host serves the read.
//   - accept: Accept header value, or empty to send none.
//   - limit: Largest accepted body size in bytes.
//
// Returns:
//   - reply: The last response. Its body is set for a 200 only.
//   - error: [ErrNotFound] for a 404. Any other failed read returns another
//     error.
func (r *Repository) get(ctx context.Context, target *url.URL, accept string, limit int64) (reply, error) {
	_, release, err := r.session.Limiter.HoldAnonymous(ctx, r.lookup.original.Host, r.registryAuth != "")
	if err != nil {
		return reply{header: http.Header{}, served: target, body: nil, status: 0},
			err //nolint:wrapcheck // The hold's error already names the canceled serial wait.
	}
	defer release()

	got, err := r.getFrom(ctx, target, accept, limit)
	if err == nil || !retriesOnOriginalHost(got.status, target.Host, r.lookup.original.Host) {
		return got, err
	}

	r.lookup.log.Debug().
		Fields(r.lookup.fields).
		Str("original_host", r.lookup.original.Host).
		Msg("Repository request failed on the redirect host, retrying on the original host")

	retry := *target
	moveToOrigin(&retry, r.lookup.original)

	got, err = r.getFrom(ctx, &retry, accept, limit)
	if err != nil {
		return got, err
	}

	*target = retry

	moveToOrigin(r.base, r.lookup.original)

	return got, nil
}

// getFrom reads one URL with the repository's token.
//
// Parameters:
//   - ctx: Context for cancellation and timeout control.
//   - target: URL to read.
//   - accept: Accept header value, or empty to send none.
//   - limit: Largest accepted body size in bytes.
//
// Returns:
//   - reply: The response. Its status is zero when none arrived.
//   - error: Non-nil unless a 200 response with a body within the limit
//     arrives.
func (r *Repository) getFrom(ctx context.Context, target *url.URL, accept string, limit int64) (reply, error) {
	got := reply{header: http.Header{}, served: target, body: nil, status: 0}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return got, fmt.Errorf("%w: %w", errFailedCreateRequest, err)
	}

	if r.token != "" {
		req.Header.Set("Authorization", r.token)
	}

	if accept != "" {
		req.Header.Set("Accept", accept)
	}

	req.Header.Set("User-Agent", meta.UserAgent)

	lookup := r.lookup

	resp, err := doRegistryRequest(lookup.log, ctx, lookup.client, lookup.session.Limiter, req, lookup.limitKey)
	if err == nil {
		resp, err = followRedirect(lookup.log, ctx, lookup.client, lookup.session.Limiter, resp, lookup.limitKey)
	}

	if err != nil {
		if ratelimit.Is(err) {
			return got, err
		}

		return got, fmt.Errorf("%w: %w", errRepositoryRequestFailed, err)
	}

	defer resp.Body.Close()

	got.header, got.status = resp.Header, resp.StatusCode

	// The client follows redirects, so the response's own request is the one
	// that was answered.
	if resp.Request != nil && resp.Request.URL != nil {
		got.served = resp.Request.URL
	}

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return got, fmt.Errorf("%w: %s", ErrNotFound, target.Path)
	default:
		return got, fmt.Errorf("%w: status %d on %s", errRepositoryRequestFailed, resp.StatusCode, target.Host)
	}

	got.body, err = readBody(resp.Body, limit)
	if err != nil {
		return got, fmt.Errorf("%w: %w", errRepositoryRequestFailed, err)
	}

	return got, nil
}

// referenceDigest returns the digest a reference is, if it is one.
//
// A tag cannot contain a colon, so a reference with one is a digest.
//
// Parameters:
//   - reference: Tag or digest.
//
// Returns:
//   - godigest.Digest: The digest, or empty for a tag.
//   - error: Non-nil if the reference has a colon and is not a digest of a
//     supported algorithm.
func referenceDigest(reference string) (godigest.Digest, error) {
	if !strings.Contains(reference, ":") {
		return "", nil
	}

	parsed, err := godigest.Parse(reference)
	if err != nil {
		return "", fmt.Errorf("%w: %q: %w", errInvalidDigest, reference, err)
	}

	return parsed, nil
}

// verifyContent checks content against the digest it was requested by.
//
// Parameters:
//   - expected: Digest the content was requested by.
//   - content: The content the registry returned.
//
// Returns:
//   - error: Non-nil if the content does not match the digest.
func verifyContent(expected godigest.Digest, content []byte) error {
	if actual := expected.Algorithm().FromBytes(content); actual != expected {
		return fmt.Errorf("%w: requested %s, received %s", errDigestMismatch, expected, actual)
	}

	return nil
}

// nextPage returns the URL of a list's next page from a Link header.
//
// Parameters:
//   - link: Value of the response's Link header, whose entry with the next
//     relation gives the following page.
//
// Returns:
//   - string: The next page's URL, or empty when the header names none.
func nextPage(link string) string {
	for entry := range strings.SplitSeq(link, ",") {
		target, params, ok := strings.Cut(strings.TrimSpace(entry), ";")
		if !ok || !strings.Contains(params, `rel="next"`) {
			continue
		}

		return strings.Trim(strings.TrimSpace(target), "<>")
	}

	return ""
}
