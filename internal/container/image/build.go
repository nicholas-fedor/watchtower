package image

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/secrets/secretsprovider"
	"github.com/moby/moby/api/types/build"
	"github.com/rs/zerolog"

	dockerClient "github.com/moby/moby/client"

	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/container/redact"
	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
)

// redactedError is a build error whose text has its credentials removed.
//
// It matches its cause with errors.Is but does not unwrap to it, so the
// credentialed text cannot be printed from the error chain.
type redactedError struct {
	// cause is the original error, which still carries the credentials.
	cause error
	// msg is the text of cause with the credentials removed.
	msg string
}

// Errors for image builds.
var (
	// errImageBuildFailed indicates the build request failed or the daemon reported a build error.
	errImageBuildFailed = errors.New("image build failed")
	// errGitDockerfileEscape indicates a Dockerfile path left the build context.
	errGitDockerfileEscape = errors.New("git dockerfile path escapes context")
	// errBuildImageIDMissing indicates a successful-looking build returned no image ID.
	errBuildImageIDMissing = errors.New("image build did not return an image ID")
	// errGitRemoteEmpty indicates no clone URL was associated.
	errGitRemoteEmpty = errors.New("git remote is empty")
)

// BuildFromGit builds an image from a Git URL context.
//
// The Docker daemon clones the repository, so Watchtower does not check it out.
// The build runs on the builder that the daemon recommends. BuildKit uses the
// credentials to clone the repository, and the Dockerfile can't read them.
//
// Parameters:
//   - log: Logger for the build.
//   - ctx: Cancellation and timeout.
//   - api: Docker client that runs the build.
//   - remote: Docker Git context URL with a full commit SHA, without credentials.
//   - credentials: User and password for an HTTPS clone, or nil for an anonymous clone.
//   - dockerfile: Dockerfile path relative to that context. Empty means Dockerfile.
//   - tags: Image tags to apply.
//
// Returns:
//   - container.ImageID: Built image ID.
//   - error: Non-nil when the build or inspect fails.
func BuildFromGit(
	log *zerolog.Logger,
	ctx context.Context,
	api dockerClient.APIClient,
	remote string,
	credentials *url.Userinfo,
	dockerfile string,
	tags []string,
) (container.ImageID, error) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return "", errGitRemoteEmpty
	}

	dockerfile, err := confinedDockerfile(dockerfile)
	if err != nil {
		return "", err
	}

	clogVal := log.With().
		Str("remote", redact.Remote(remote)).
		Str("dockerfile", dockerfile).
		Strs("tags", tags).
		Logger()
	clog := &clogVal

	ping, err := api.Ping(ctx, dockerClient.PingOptions{})
	if err != nil {
		// A proxy can refuse the ping and still allow the build. The daemon then
		// chooses the builder of a public repository. A private one is built with
		// BuildKit, because the classic builder can store credentials in the image.
		clog.Debug().
			Err(err).
			Msg("Ping failed. Building without a recommended builder")

		if credentials != nil {
			ping.BuilderVersion = build.BuilderBuildKit
		}
	}

	options := dockerClient.ImageBuildOptions{
		RemoteContext: remote,
		Tags:          tags,
		Remove:        true,
		Dockerfile:    dockerfile,
		Version:       ping.BuilderVersion,
	}

	if credentials != nil {
		parsed, err := url.Parse(remote)
		if err != nil {
			return "", fmt.Errorf("parse git remote: %w", err)
		}

		// BuildKit keeps the context URL in its build history, so it gets the
		// credentials as a secret. The classic builder takes them only in the URL.
		if options.Version == build.BuilderBuildKit {
			err = cloneWithBuildKit(ctx, api, options, gitAuthSecret(parsed.Host, credentials))
			if err != nil {
				return "", err
			}
		} else {
			parsed.User = credentials
			options.RemoteContext = parsed.String()
		}
	}

	var imageID container.ImageID

	// BuildKit before v0.31 can't pull even a public base image without a
	// session. See https://github.com/moby/buildkit/pull/6744.
	if options.Version == build.BuilderBuildKit {
		imageID, err = runBuildWithSession(ctx, api, options, nil)
	} else {
		imageID, err = runBuild(ctx, api, options)
	}

	if err != nil {
		return "", redactBuildError(err, options.RemoteContext)
	}

	if imageID == "" && len(tags) > 0 {
		inspected, inspectErr := api.ImageInspect(ctx, tags[0])
		if inspectErr != nil {
			return "", fmt.Errorf("inspect built image: %w", inspectErr)
		}

		imageID = container.ImageID(inspected.ID)
	}

	if imageID == "" {
		return "", errBuildImageIDMissing
	}

	clog.Debug().
		Str("image_id", imageID.ShortID()).
		Msg(logging.BuiltGitImage)

	return imageID, nil
}

// confinedDockerfile rejects Dockerfile paths that leave the build context.
//
// Parameters:
//   - dockerfile: Path relative to the context. Empty means Dockerfile.
//
// Returns:
//   - string: Clean slash-separated relative path.
//   - error: Non-nil when the path is absolute or walks above the context.
func confinedDockerfile(dockerfile string) (string, error) {
	dockerfile = strings.TrimSpace(dockerfile)
	if dockerfile == "" {
		return provenance.DefaultDockerfile, nil
	}

	cleaned := path.Clean(filepath.ToSlash(dockerfile))
	if path.IsAbs(cleaned) || !filepath.IsLocal(filepath.FromSlash(cleaned)) {
		return "", fmt.Errorf("%w: %s", errGitDockerfileEscape, dockerfile)
	}

	return cleaned, nil
}

// gitAuthSecret returns the build secret that BuildKit clones a repository with.
//
// The secret applies only to host, so BuildKit does not send it to another Git
// server that the Dockerfile fetches from.
//
// Parameters:
//   - host: Host of the Git context URL, with its port when the URL has one.
//   - credentials: User and password for the host.
//
// Returns:
//   - map[string][]byte: Secret by its BuildKit name.
func gitAuthSecret(host string, credentials *url.Userinfo) map[string][]byte {
	password, _ := credentials.Password()
	encoded := base64.StdEncoding.EncodeToString([]byte(credentials.Username() + ":" + password))

	// Git sends the secret as its Authorization header.
	// See https://docs.docker.com/build/building/secrets/#git-authentication-for-remote-contexts.
	return map[string][]byte{llb.GitAuthHeaderKey + "." + host: []byte("basic " + encoded)}
}

// cloneWithBuildKit clones a private repository into BuildKit's cache.
//
// The build that follows uses that clone instead of the credentials, because a
// Dockerfile can read every secret of its build.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - api: Docker client that runs the build.
//   - options: Request of the build that needs the clone. Its URL needs a full
//     commit SHA, because BuildKit asks the host again about any other ref.
//   - secrets: Secrets that BuildKit clones the repository with.
//
// Returns:
//   - error: Non-nil when BuildKit cannot clone the repository.
func cloneWithBuildKit(
	ctx context.Context,
	api dockerClient.APIClient,
	options dockerClient.ImageBuildOptions,
	secrets map[string][]byte,
) error {
	// BuildKit has no request that only clones. It clones the repository to read
	// the Dockerfile and stops when that file is missing. The name is random, so
	// the repository can't provide the file.
	options.Dockerfile = rand.Text()
	options.Tags = nil

	_, err := runBuildWithSession(ctx, api, options, secrets)
	if err != nil && !strings.Contains(err.Error(), options.Dockerfile+": no such file") {
		return fmt.Errorf("clone repository: %w", err)
	}

	return nil
}

// runBuild sends one build request and waits for the build to finish.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - api: Docker client that runs the build.
//   - options: Build request.
//
// Returns:
//   - container.ImageID: Image ID from the build stream, or empty when it has none.
//   - error: Non-nil when the request or the build fails.
func runBuild(
	ctx context.Context,
	api dockerClient.APIClient,
	options dockerClient.ImageBuildOptions,
) (container.ImageID, error) {
	result, err := api.ImageBuild(ctx, http.NoBody, options)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errImageBuildFailed, err)
	}
	defer result.Body.Close()

	return consumeBuildStream(result.Body)
}

// runBuildWithSession runs one BuildKit build with a client session.
//
// The session is a second connection to the daemon that is open during the
// build. BuildKit reads the secrets over it. A session that fails does not stop
// the build, because BuildKit can finish a build that needs nothing from it.
//
// Parameters:
//   - ctx: Cancellation and timeout.
//   - api: Docker client that runs the build.
//   - options: Build request.
//   - secrets: Secret values by name, or nil for none.
//
// Returns:
//   - container.ImageID: Image ID from the build stream, or empty when it has none.
//   - error: Non-nil when the session cannot be created or the build fails. A build error includes why the session failed, if it did.
func runBuildWithSession(
	ctx context.Context,
	api dockerClient.APIClient,
	options dockerClient.ImageBuildOptions,
	secrets map[string][]byte,
) (container.ImageID, error) {
	// DialHijack takes the HTTP host and the path from its URL. The client's other
	// requests get both from the Docker host, such as tcp://proxy:2375/docker. A
	// proxy can route by either one.
	host, err := dockerClient.ParseHostURL(api.DaemonHost())
	if err != nil {
		return "", fmt.Errorf("parse Docker host: %w", err)
	}

	sessionURL := url.URL{Host: host.Host, Path: path.Join(host.Path, "/session")}
	if host.Scheme == "unix" || host.Scheme == "npipe" {
		sessionURL.Host = dockerClient.DummyHost
	}

	buildSession, err := session.NewSession(ctx, "")
	if err != nil {
		return "", fmt.Errorf("create build session: %w", err)
	}

	buildSession.Allow(secretsprovider.FromMap(secrets))
	options.SessionID = buildSession.ID()

	sessionCtx, endSession := context.WithCancel(ctx)
	defer endSession()

	sessionDone := make(chan error, 1)

	go func() {
		sessionDone <- buildSession.Run(sessionCtx, func(ctx context.Context, proto string, meta map[string][]string) (net.Conn, error) {
			return api.DialHijack(ctx, sessionURL.String(), proto, meta)
		})
	}()

	imageID, err := runBuild(ctx, api, options)

	endSession()

	sessionErr := <-sessionDone
	// A connection that was still opening when the build ended returns the
	// cancellation, which says nothing about the build.
	if err != nil && sessionErr != nil && !errors.Is(sessionErr, context.Canceled) {
		// The session error is text only, so its own timeout does not look like
		// the timeout of the build.
		return "", fmt.Errorf("%w (build session failed: %s)", err, sessionErr.Error())
	}

	return imageID, err
}

// consumeBuildStream reads a Docker build stream and returns the last image ID.
//
// Parameters:
//   - body: Build response body.
//
// Returns:
//   - container.ImageID: Last aux ID, or empty.
//   - error: Non-nil when the stream reports a build error.
func consumeBuildStream(body io.Reader) (container.ImageID, error) {
	decoder := json.NewDecoder(body)

	var lastID string

	for {
		var line struct {
			Stream string          `json:"stream"`
			Error  string          `json:"error"`
			Aux    json.RawMessage `json:"aux"`
		}

		err := decoder.Decode(&line)
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return "", fmt.Errorf("read build stream: %w", err)
		}

		if line.Error != "" {
			return "", fmt.Errorf("%w: %s", errImageBuildFailed, line.Error)
		}

		if id := auxImageID(line.Aux); id != "" {
			lastID = id
		}
	}

	return container.ImageID(lastID), nil
}

// auxImageID returns the image ID from a Docker build aux payload.
//
// BuildKit may send a string trace instead of an object. Those are ignored.
//
// Parameters:
//   - aux: Raw aux JSON value.
//
// Returns:
//   - string: Image ID, or empty.
func auxImageID(aux json.RawMessage) string {
	aux = bytes.TrimSpace(aux)
	if len(aux) == 0 || aux[0] != '{' {
		return ""
	}

	var payload struct {
		ID string `json:"ID"`
	}

	err := json.Unmarshal(aux, &payload)
	if err != nil {
		return ""
	}

	return payload.ID
}

// Error returns the text of the cause with its credentials removed.
//
// Returns:
//   - string: Redacted error text.
func (e *redactedError) Error() string {
	return e.msg
}

// Is reports whether the original cause matches target.
//
// Parameters:
//   - target: Error to match.
//
// Returns:
//   - bool: True when the cause matches target.
func (e *redactedError) Is(target error) bool {
	return errors.Is(e.cause, target)
}

// redactBuildError removes Git credentials from a build error.
//
// The Docker daemon may echo the context URL that it was given. The original
// error is returned unchanged when it contains no userinfo. A redacted error
// still matches the original cause.
//
// Parameters:
//   - err: Build client or stream error.
//   - remote: Git context URL sent to the daemon.
//
// Returns:
//   - error: err, or an error with userinfo replaced.
func redactBuildError(err error, remote string) error {
	msg := redact.Userinfo(err.Error(), remote)
	if msg == err.Error() {
		return err
	}

	return &redactedError{cause: err, msg: msg}
}
