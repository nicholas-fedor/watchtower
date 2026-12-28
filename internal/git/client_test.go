package git

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	composeLabels "github.com/nicholas-fedor/watchtower/internal/compose/labels"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/labels"
	"github.com/nicholas-fedor/watchtower/internal/container/oci"
	"github.com/nicholas-fedor/watchtower/internal/container/provenance"
	"github.com/nicholas-fedor/watchtower/internal/git/provider"
	"github.com/nicholas-fedor/watchtower/internal/git/semver"
	gitConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/git"
	"github.com/nicholas-fedor/watchtower/internal/testutil/containerfixture"
	"github.com/nicholas-fedor/watchtower/internal/testutil/modelfixture"
)

// stubLister lists fixed refs, or fails with a fixed error.
type stubLister struct {
	refs []RemoteRef
	err  error
}

// List returns the configured refs and error, or the context's error once it
// has ended, as go-git's ls-remote does.
//
// Parameters:
//   - ctx: Request context.
//
// Returns:
//   - []RemoteRef: The configured refs.
//   - error: The context's error, or the configured error.
func (s stubLister) List(ctx context.Context, _ string) ([]RemoteRef, error) {
	err := ctx.Err()
	if err != nil {
		return nil, err
	}

	return s.refs, s.err
}

func testClient(t *testing.T, refs []RemoteRef) *Client {
	t.Helper()

	nop := zerolog.Nop()
	client := New(&nop, Options{})
	client.lister = stubLister{refs: refs}

	return client
}

// TestCheckContainer_RejectedApply checks a Compose container after one or more
// failed applies. A container labeled with the commit of a failed apply is
// stale whatever commit the remote is at.
func TestCheckContainer_RejectedApply(t *testing.T) {
	t.Parallel()

	const (
		accepted = "aaa1111111"
		failed   = "bbb2222222"
		newer    = "ccc3333333"
	)

	// apply is one failed apply.
	type apply struct {
		// running is the commit label of the container before the apply.
		running string
		// commit is the commit that failed to apply.
		commit string
	}

	tests := []struct {
		name    string
		applies []apply
		// running is the container's commit label at the time of the check.
		running string
		// remote is the commit the branch is at.
		remote string
		want   bool
	}{
		{
			name:    "same commit fails once",
			applies: []apply{{running: accepted, commit: failed}},
			running: failed,
			remote:  failed,
			want:    true,
		},
		{
			name:    "same commit fails again",
			applies: []apply{{running: accepted, commit: failed}, {running: failed, commit: failed}},
			running: failed,
			remote:  failed,
			want:    true,
		},
		{
			name:    "same commit fails again on a container without a commit",
			applies: []apply{{running: "", commit: failed}, {running: failed, commit: failed}},
			running: failed,
			remote:  failed,
			want:    true,
		},
		{
			name:    "newer commit fails after recreating the container",
			applies: []apply{{running: accepted, commit: failed}, {running: failed, commit: newer}},
			running: newer,
			remote:  newer,
			want:    true,
		},
		{
			name:    "newer commit fails before recreating the container",
			applies: []apply{{running: accepted, commit: failed}, {running: failed, commit: newer}},
			running: failed,
			remote:  failed,
			want:    true,
		},
		{
			name:    "branch is reset to the accepted commit",
			applies: []apply{{running: accepted, commit: failed}},
			running: failed,
			remote:  accepted,
			want:    true,
		},
		{
			name:    "branch is reset and the container was never recreated",
			applies: []apply{{running: accepted, commit: failed}},
			running: accepted,
			remote:  accepted,
			want:    false,
		},
		{
			name:    "container was recreated at another commit",
			applies: []apply{{running: accepted, commit: failed}},
			running: newer,
			remote:  newer,
			want:    false,
		},
		{
			name:    "earlier failure is forgotten once the container runs an accepted commit",
			applies: []apply{{running: accepted, commit: failed}, {running: accepted, commit: newer}},
			running: failed,
			remote:  failed,
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			lister := &mutableLister{refs: nil}
			client := testClient(t, nil)
			client.lister = lister

			// check returns the check result of the container labeled with the
			// running commit while the branch is at the remote commit.
			check := func(running, remote string) CheckResult {
				lister.refs = []RemoteRef{{Name: "refs/heads/main", Hash: remote}}

				result, err := CheckContainer(t.Context(), client, composeContainer("web", "api", "1", running), gitConfig.Defaults{})
				require.NoError(t, err)

				return result
			}

			// A container without a commit label counts as running the commit
			// that this check observes.
			require.False(t, check(accepted, accepted).Stale)

			for _, apply := range tt.applies {
				result := check(apply.running, apply.commit)
				require.True(t, result.Stale)

				client.RejectApply(composeContainer("web", "api", "1", apply.running), result)
			}

			got := check(tt.running, tt.remote)
			assert.Equal(t, tt.want, got.Stale)
			assert.Equal(t, tt.remote, got.Commit)
		})
	}
}

// TestCheckContainer_RejectedApplyPaths checks that a rejection still applies
// when the failed apply changed the container's path labels. The user's own
// docker compose up writes host paths, and Watchtower's apply writes the paths
// inside its own container.
func TestCheckContainer_RejectedApplyPaths(t *testing.T) {
	t.Parallel()

	const commit = "bbb2222222"

	before := composeContainer("web", "api", "1", "aaa1111111")
	before.SetLabel(composeLabels.ComposeConfigFilesLabel, "/home/user/web/compose.yaml")

	after := composeContainer("web", "api", "1", commit)
	after.SetLabel(composeLabels.ComposeConfigFilesLabel, "/projects/web/compose.yaml")
	after.SetLabel(labels.ComposeDir, "/projects/web")

	client := testClient(t, []RemoteRef{{Name: "refs/heads/main", Hash: commit}})

	result, err := CheckContainer(t.Context(), client, before, gitConfig.Defaults{})
	require.NoError(t, err)

	client.RejectApply(before, result)

	got, err := CheckContainer(t.Context(), client, after, gitConfig.Defaults{})
	require.NoError(t, err)
	assert.True(t, got.Stale)
}

// TestCheckContainer_RejectedApplyPolicy checks that a retry under a patch
// policy stays within the release the container ran before the failed apply. The
// retry goes back to that release when the remote withdraws the failed one.
// Another container that already runs the failed release has no effect on it.
func TestCheckContainer_RejectedApplyPolicy(t *testing.T) {
	t.Parallel()

	const (
		running = "aaa1111111"
		patch   = "bbb2222222"
		major   = "ccc3333333"
	)

	refs := []RemoteRef{
		{Name: "refs/tags/v1.2.3", Hash: running},
		{Name: "refs/tags/v1.2.4", Hash: patch},
		{Name: "refs/tags/v2.0.0", Hash: major},
	}

	tests := []struct {
		name string
		// commit and tag are the container's labels before the apply.
		commit string
		tag    string
	}{
		{name: "tag label", commit: running, tag: "v1.2.3"},
		{name: "tag label without the v prefix", commit: running, tag: "1.2.3"},
		{name: "commit label", commit: running, tag: ""},
		{name: "no label, observed release", commit: "", tag: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// member returns the container labeled with a commit and a tag.
			member := func(commit, tag string) *container.Container {
				c := composeContainer("web", "api", "1", commit)
				c.SetLabel(labels.GitSemverPolicy, semver.PolicyPatch)
				c.SetLabel(labels.GitLastTag, tag)

				return c
			}

			lister := &mutableLister{refs: refs[:1]}
			client := testClient(t, nil)
			client.lister = lister

			before := member(tt.commit, tt.tag)

			got, err := CheckContainer(t.Context(), client, before, gitConfig.Defaults{})
			require.NoError(t, err)
			require.False(t, got.Stale)

			lister.refs = refs

			result, err := CheckContainer(t.Context(), client, before, gitConfig.Defaults{})
			require.NoError(t, err)
			require.True(t, result.Stale)

			// A session checks every container before it applies the first
			// project. The release of this one must not become the baseline of
			// a container without a revision.
			other := composeContainer("other", "api", "1", patch)
			other.SetLabel(labels.GitSemverPolicy, semver.PolicyPatch)

			got, err = CheckContainer(t.Context(), client, other, gitConfig.Defaults{})
			require.NoError(t, err)
			require.False(t, got.Stale)

			client.RejectApply(before, result)

			// The failed apply may or may not have recreated the container.
			for _, c := range []*container.Container{before, member(patch, "v1.2.4")} {
				got, err = CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
				require.NoError(t, err)
				assert.True(t, got.Stale)
				assert.Equal(t, "v1.2.4", got.Tag)
			}

			lister.refs = refs[:1]

			got, err = CheckContainer(t.Context(), client, member(patch, "v1.2.4"), gitConfig.Defaults{})
			require.NoError(t, err)
			assert.True(t, got.Stale)
			assert.Equal(t, "v1.2.3", got.Tag)
			assert.Equal(t, running, got.Commit)

			// A container that the failed apply didn't recreate still runs the
			// earlier release.
			got, err = CheckContainer(t.Context(), client, before, gitConfig.Defaults{})
			require.NoError(t, err)
			assert.False(t, got.Stale)
		})
	}
}

// TestCheckContainer_RejectedApplyWithdrawn checks which release a retry under
// a patch policy goes back to once the remote has withdrawn the failed one.
func TestCheckContainer_RejectedApplyWithdrawn(t *testing.T) {
	t.Parallel()

	const (
		running = "aaa1111111"
		failed  = "bbb2222222"
		other   = "ccc3333333"
	)

	tests := []struct {
		name string
		// commit and tag are the container's labels before the apply.
		commit string
		tag    string
		// tags are the remote's tags without the failed release.
		tags map[string]string
		// gone are the tags that the remote withdraws with the failed release.
		gone       map[string]string
		wantCommit string
		wantTag    string
		wantErr    error
	}{
		{
			name:       "release tag points to another commit",
			commit:     running,
			tag:        "v1.2.3",
			tags:       map[string]string{"v1.2.3": other},
			wantCommit: running,
			wantTag:    "v1.2.3",
		},
		{
			name:       "release tag is gone",
			commit:     running,
			tag:        "v1.2.3",
			tags:       map[string]string{"v1.2.2": other},
			wantCommit: running,
			wantTag:    "v1.2.3",
		},
		{
			name:       "commit has a higher release tag too",
			commit:     running,
			tag:        "v1.2.3",
			tags:       map[string]string{"v1.2.3": running, "v2.0.0": running},
			wantCommit: running,
			wantTag:    "v1.2.3",
		},
		{
			name:       "short commit",
			commit:     running[:7],
			tag:        "v1.2.3",
			tags:       map[string]string{"v1.2.3": running},
			wantCommit: running,
			wantTag:    "v1.2.3",
		},
		{
			name:       "revision label without a commit",
			commit:     "dev",
			tag:        "v1.2.3",
			tags:       map[string]string{"v1.2.3": running},
			wantCommit: running,
			wantTag:    "v1.2.3",
		},
		{
			name:       "tag without the v prefix",
			commit:     "",
			tag:        "1.2.3",
			tags:       map[string]string{"v1.2.3": running},
			wantCommit: running,
			wantTag:    "v1.2.3",
		},
		{
			name:       "remote tag without the v prefix",
			commit:     "",
			tag:        "v1.2.3",
			tags:       map[string]string{"1.2.3": running},
			wantCommit: running,
			wantTag:    "1.2.3",
		},
		{
			name:       "release tag was never a label and is gone",
			commit:     running,
			tag:        "",
			tags:       map[string]string{"v2.0.0": other},
			gone:       map[string]string{"v1.2.3": running},
			wantCommit: running,
			wantTag:    "v1.2.3",
		},
		{
			name:    "release tag is gone and the revision label is too short for a commit",
			commit:  "bad",
			tag:     "v1.2.3",
			tags:    map[string]string{"v1.2.2": other},
			wantErr: errRefNotFound,
		},
		{
			name:    "release tag is gone and the commit is unknown",
			commit:  "",
			tag:     "v1.2.3",
			tags:    map[string]string{"v1.2.2": other},
			wantErr: errRefNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// member returns the container labeled with a commit and a tag.
			member := func(commit, tag string) *container.Container {
				c := composeContainer("web", "api", "1", commit)
				c.SetLabel(labels.GitSemverPolicy, semver.PolicyPatch)
				c.SetLabel(labels.GitLastTag, tag)

				return c
			}

			var withdrawn []RemoteRef
			for name, hash := range tt.tags {
				withdrawn = append(withdrawn, RemoteRef{Name: "refs/tags/" + name, Hash: hash})
			}

			refs := append(slices.Clone(withdrawn), RemoteRef{Name: "refs/tags/v1.2.4", Hash: failed})
			for name, hash := range tt.gone {
				refs = append(refs, RemoteRef{Name: "refs/tags/" + name, Hash: hash})
			}

			lister := &mutableLister{refs: refs}
			client := testClient(t, nil)
			client.lister = lister

			before := member(tt.commit, tt.tag)

			result, err := CheckContainer(t.Context(), client, before, gitConfig.Defaults{})
			require.NoError(t, err)
			require.Equal(t, failed, result.Commit)

			client.RejectApply(before, result)

			lister.refs = withdrawn

			got, err := CheckContainer(t.Context(), client, member(failed, "v1.2.4"), gitConfig.Defaults{})
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.wantErr == nil, got.Stale)
			assert.Equal(t, tt.wantCommit, got.Commit)
			assert.Equal(t, tt.wantTag, got.Tag)
		})
	}
}

// TestCheckContainer_RejectedApplyUntagged checks that a retry goes on with the
// failed release when the container's earlier commit has no release tag.
func TestCheckContainer_RejectedApplyUntagged(t *testing.T) {
	t.Parallel()

	const failed = "bbb2222222"

	client := testClient(t, []RemoteRef{{Name: "refs/tags/v1.2.4", Hash: failed}})

	before := composeContainer("web", "api", "1", "aaa1111111")
	before.SetLabel(labels.GitSemverPolicy, semver.PolicyPatch)

	result, err := CheckContainer(t.Context(), client, before, gitConfig.Defaults{})
	require.NoError(t, err)

	client.RejectApply(before, result)

	after := composeContainer("web", "api", "1", failed)
	after.SetLabel(labels.GitSemverPolicy, semver.PolicyPatch)
	after.SetLabel(labels.GitLastTag, "v1.2.4")

	got, err := CheckContainer(t.Context(), client, after, gitConfig.Defaults{})
	require.NoError(t, err)
	assert.True(t, got.Stale)
	assert.Equal(t, failed, got.Commit)
}

// TestCheckContainer_RejectedApplyRedeploy checks a container that took the
// place of the one from before a failed apply. It is stale when the failed apply
// created it. A container that the user deployed is up to date at the same
// commit.
func TestCheckContainer_RejectedApplyRedeploy(t *testing.T) {
	t.Parallel()

	const failed = "bbb2222222"

	tests := []struct {
		name string
		// repo is the repository from before the apply.
		repo string
		// labels replace labels of the container from before the apply.
		labels map[string]string
		// imageCommit is the commit in the image's revision label.
		imageCommit string
		want        bool
	}{
		{
			name:   "failed apply",
			repo:   "https://example.com/org/app.git",
			labels: map[string]string{labels.GitLastCommit: failed},
			want:   true,
		},
		{
			name:   "failed apply that changed the ref",
			repo:   "https://example.com/org/app.git",
			labels: map[string]string{labels.GitLastCommit: failed, labels.GitRef: "release"},
			want:   true,
		},
		{
			name:   "failed apply of a repository with credentials",
			repo:   "https://user:token@example.com/org/app.git",
			labels: map[string]string{labels.GitLastCommit: failed, labels.GitRepo: "https://example.com/org/app.git"},
			want:   true,
		},
		{
			name:   "user, no revision",
			repo:   "https://example.com/org/app.git",
			labels: map[string]string{labels.GitLastCommit: ""},
			want:   false,
		},
		{
			name:        "user, image with the failed commit",
			repo:        "https://example.com/org/app.git",
			labels:      map[string]string{labels.GitLastCommit: ""},
			imageCommit: failed,
			want:        false,
		},
		{
			name:   "user, fork with the failed commit",
			repo:   "https://example.com/org/app.git",
			labels: map[string]string{labels.GitLastCommit: failed, labels.GitRepo: "https://example.com/fork/app.git"},
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := testClient(t, []RemoteRef{
				{Name: "refs/heads/main", Hash: failed},
				{Name: "refs/heads/release", Hash: failed},
			})

			before := composeContainer("web", "api", "1", "aaa1111111")
			before.SetLabel(labels.GitRepo, tt.repo)

			result, err := CheckContainer(t.Context(), client, before, gitConfig.Defaults{})
			require.NoError(t, err)
			require.True(t, result.Stale)

			client.RejectApply(before, result)

			after := labeledImageContainer(maps.Clone(before.ContainerInfo().Config.Labels), "app:latest", ociImageLabels(tt.imageCommit, ""))
			after.ContainerInfo().ID = "new"

			for name, value := range tt.labels {
				after.SetLabel(name, value)
			}

			got, err := CheckContainer(t.Context(), client, after, gitConfig.Defaults{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Stale)
		})
	}
}

// TestClient_Accept checks which failed applies each way to accept a container
// clears. An apply brings up all containers of the service, and a Git URL build
// replaces one container.
func TestClient_Accept(t *testing.T) {
	t.Parallel()

	const commit = "bbb2222222"

	tests := []struct {
		name   string
		accept func(client *Client, target *container.Container)
		// wantReplica is true when the check still finds another container of the
		// service stale.
		wantReplica bool
	}{
		{name: "apply", accept: (*Client).AcceptApply, wantReplica: false},
		{name: "build", accept: (*Client).AcceptBuild, wantReplica: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := testClient(t, []RemoteRef{{Name: "refs/heads/main", Hash: commit}})
			accepted := composeContainer("web", "api", "1", commit)
			replica := composeContainer("web", "api", "2", commit)
			service := composeContainer("web", "worker", "1", commit)
			project := composeContainer("other", "api", "1", commit)

			for _, c := range []*container.Container{accepted, replica, service, project} {
				result, err := CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
				require.NoError(t, err)

				client.RejectApply(c, result)
			}

			tt.accept(client, accepted)

			// stale reports whether the check finds a container stale.
			stale := func(c *container.Container) bool {
				got, err := CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
				require.NoError(t, err)

				return got.Stale
			}

			assert.False(t, stale(accepted))
			assert.Equal(t, tt.wantReplica, stale(replica))
			assert.True(t, stale(service), "another service")
			assert.True(t, stale(project), "another project")
		})
	}
}

// TestClient_RejectApply_OmittedReplica checks a replica that Compose leaves out
// of an apply that recreates another container of its service. The replica stays
// at a commit that failed earlier. It is still stale when the branch goes back
// to that commit.
func TestClient_RejectApply_OmittedReplica(t *testing.T) {
	t.Parallel()

	const (
		accepted = "aaa1111111"
		failed   = "bbb2222222"
		newer    = "ccc3333333"
	)

	lister := &mutableLister{refs: nil}
	client := testClient(t, nil)
	client.lister = lister

	// check returns the check result of the replica while the branch is at the
	// remote commit.
	check := func(replica *container.Container, remote string) CheckResult {
		lister.refs = []RemoteRef{{Name: "refs/heads/main", Hash: remote}}

		result, err := CheckContainer(t.Context(), client, replica, gitConfig.Defaults{})
		require.NoError(t, err)

		return result
	}

	before := composeContainer("web", "api", "2", accepted)
	client.RejectApply(before, check(before, failed))

	omitted := composeContainer("web", "api", "2", failed)
	result := check(omitted, newer)

	client.AcceptApply(composeContainer("web", "api", "1", failed))
	client.RejectApply(omitted, result)

	got := check(omitted, failed)
	assert.True(t, got.Stale)
	assert.Equal(t, accepted, got.lastCommit)
}

// TestClient_RejectApply_Ignored checks calls that don't record a failed apply.
// A container without a Compose project or service can't be matched after a
// recreation.
func TestClient_RejectApply_Ignored(t *testing.T) {
	t.Parallel()

	const commit = "bbb2222222"

	result := CheckResult{Commit: commit}

	client := testClient(t, nil)
	client.RejectApply(nil, result)
	client.RejectApply(composeContainer("web", "api", "1", commit), CheckResult{})
	client.RejectApply(composeContainer("", "api", "1", commit), result)
	client.RejectApply(composeContainer("web", "", "1", commit), result)
	client.AcceptApply(nil)
	client.AcceptBuild(nil)
	assert.Empty(t, client.rejected)

	var nilClient *Client

	nilClient.RejectApply(composeContainer("web", "api", "1", commit), result)
	nilClient.AcceptApply(composeContainer("web", "api", "1", commit))
	nilClient.AcceptBuild(composeContainer("web", "api", "1", commit))
}

// composeContainer returns a Compose container that watches the main branch.
//
// Parameters:
//   - project: Compose project name.
//   - service: Compose service name.
//   - number: Container number within the service.
//   - commit: The git-last-commit label, or empty for a container without one.
//
// Returns:
//   - *container.Container: The labeled container.
func composeContainer(project, service, number, commit string) *container.Container {
	return labeledContainer(map[string]string{
		labels.GitRepo:                       "https://example.com/org/app.git",
		labels.GitRef:                        "main",
		labels.GitLastCommit:                 commit,
		composeLabels.ComposeProjectLabel:    project,
		composeLabels.ComposeServiceLabel:    service,
		composeLabels.ComposeContainerNumber: number,
	})
}

// TestClient_UnrestartedBuild checks that a recorded no-restart build is found
// only for the same container and commit.
func TestClient_UnrestartedBuild(t *testing.T) {
	t.Parallel()

	const (
		commit = "0123456789abcdef0123456789abcdef01234567"
		image  = container.ImageID("sha256:built")
	)

	client := testClient(t, nil)
	assert.Empty(t, client.UnrestartedBuild("app", commit), "nothing recorded yet")

	client.RecordUnrestartedBuild("app", commit, image)

	assert.Equal(t, image, client.UnrestartedBuild("app", commit))
	assert.Equal(t, image, client.UnrestartedBuild("app", "0123456789AB"), "a short or uppercase SHA names the same commit")
	assert.Empty(t, client.UnrestartedBuild("app", "fedcba9876543210fedcba9876543210fedcba98"), "the remote advanced")
	assert.Empty(t, client.UnrestartedBuild("other", commit), "another container")
	assert.Empty(t, client.UnrestartedBuild("app", ""))

	client.RecordUnrestartedBuild("app", "fedcba9876543210fedcba9876543210fedcba98", "sha256:newer")
	assert.Empty(t, client.UnrestartedBuild("app", commit), "a newer build replaces the record")

	client.RecordUnrestartedBuild("skipped", commit, "")
	assert.Empty(t, client.UnrestartedBuild("skipped", commit), "an empty image is not recorded")

	var nilClient *Client

	nilClient.RecordUnrestartedBuild("app", commit, image)
	assert.Empty(t, nilClient.UnrestartedBuild("app", commit))
}

func TestCheck_NoStampIsNotStale(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/heads/main", Hash: "aaa111"},
	})

	result, err := client.Check(t.Context(), CheckRequest{
		Repo: "https://example.com/org/app.git",
		Ref:  "main",
	})
	require.NoError(t, err)
	assert.False(t, result.Stale)
	assert.Equal(t, "aaa111", result.Commit)
	assert.Equal(t, kindBranch, result.Kind)
	assert.Equal(t, "main", result.Ref)
}

func TestSameRevision(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		observed  string
		remote    string
		wantEqual bool
	}{
		{name: "exact", observed: "abc123def456", remote: "abc123def456", wantEqual: true},
		{name: "case", observed: "ABC123DEF456", remote: "abc123def456", wantEqual: true},
		{name: "short prefix", observed: "abc123d", remote: "abc123def4567890", wantEqual: true},
		{name: "full contains short", observed: "abc123def4567890", remote: "abc123d", wantEqual: true},
		{name: "different", observed: "abc123def456", remote: "fff123def456", wantEqual: false},
		{name: "too short", observed: "abc123", remote: "abc123def456", wantEqual: false},
		{name: "empty", observed: "", remote: "abc123def456", wantEqual: false},
		{name: "non hex", observed: "not-a-sha", remote: "not-a-sha", wantEqual: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.wantEqual, sameRevision(tt.observed, tt.remote))
		})
	}
}

func TestCheck_RejectsUnsafeRef(t *testing.T) {
	t.Parallel()

	client := testClient(t, nil)
	_, err := client.Check(t.Context(), CheckRequest{
		Repo: "https://example.com/org/app.git",
		Ref:  "foo..bar",
	})
	require.ErrorIs(t, err, errInvalidRef)
}

func TestCheck_BranchSHACompare(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/heads/main", Hash: "bbb222"},
	})

	fresh, err := client.Check(t.Context(), CheckRequest{
		Repo:       "https://example.com/org/app.git",
		Ref:        "main",
		LastCommit: "bbb222",
	})
	require.NoError(t, err)
	assert.False(t, fresh.Stale)

	stale, err := client.Check(t.Context(), CheckRequest{
		Repo:       "https://example.com/org/app.git",
		Ref:        "main",
		LastCommit: "old",
	})
	require.NoError(t, err)
	assert.True(t, stale.Stale)
	assert.Equal(t, "bbb222", stale.Commit)
}

func TestCheck_PrefersPeeledAnnotatedTag(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/tags/v1.0.0", Hash: "tagobject"},
		{Name: "refs/tags/v1.0.0^{}", Hash: "commitsha"},
	})

	result, err := client.Check(t.Context(), CheckRequest{
		Repo:       "https://example.com/org/app.git",
		Ref:        "v1.0.0",
		LastCommit: "old",
	})
	require.NoError(t, err)
	assert.Equal(t, "commitsha", result.Commit)
	assert.Equal(t, "v1.0.0", result.Tag)
	assert.Equal(t, kindTag, result.Kind)
}

func TestListTags_PrefersPeeledHash(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/tags/v1.2.3", Hash: "tagobject"},
		{Name: "refs/tags/v1.2.3^{}", Hash: "commitsha"},
		{Name: "refs/tags/v1.2.4", Hash: "plain"},
	})

	tags, err := client.listTags(t.Context(), "https://example.com/org/app.git", "")
	require.NoError(t, err)

	byName := map[string]string{}
	for _, tag := range tags {
		byName[tag.Name] = tag.Hash
	}

	assert.Equal(t, "commitsha", byName["v1.2.3"])
	assert.Equal(t, "plain", byName["v1.2.4"])
}

func TestCheck_ResolvesHeadsThenTags(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/tags/v1.0.0", Hash: "tagsha"},
	})

	result, err := client.Check(t.Context(), CheckRequest{
		Repo:       "https://example.com/org/app.git",
		Ref:        "v1.0.0",
		LastCommit: "old",
	})
	require.NoError(t, err)
	assert.True(t, result.Stale)
	assert.Equal(t, "tagsha", result.Commit)
	assert.Equal(t, "v1.0.0", result.Tag)
	assert.Equal(t, kindTag, result.Kind)
}

func TestCheck_MissingRef(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/heads/main", Hash: "aaa"},
	})

	_, err := client.Check(t.Context(), CheckRequest{
		Repo: "https://example.com/org/app.git",
		Ref:  "missing",
	})
	require.ErrorIs(t, err, errRefNotFound)
}

func TestCheck_TagPolicyIgnoresNonSemver(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/tags/v1.2.3", Hash: "old"},
		{Name: "refs/tags/v1.2.4", Hash: "new"},
		{Name: "refs/tags/nightly", Hash: "nope"},
		{Name: "refs/tags/v1.3.0", Hash: "minor"},
	})

	patch, err := client.Check(t.Context(), CheckRequest{
		Repo:    "https://example.com/org/app.git",
		Policy:  semver.PolicyPatch,
		LastTag: "v1.2.3",
	})
	require.NoError(t, err)
	assert.True(t, patch.Stale)
	assert.Equal(t, "v1.2.4", patch.Tag)
	assert.Equal(t, "new", patch.Commit)

	none, err := client.Check(t.Context(), CheckRequest{
		Repo:    "https://example.com/org/app.git",
		Policy:  semver.PolicyPatch,
		LastTag: "v1.2.4",
	})
	require.NoError(t, err)
	assert.False(t, none.Stale)
	assert.Empty(t, none.Commit)
}

// TestNew_nilLog verifies that New builds a usable client without a logger.
func TestNew_nilLog(t *testing.T) {
	t.Parallel()

	client := New(nil, Options{})
	require.NotNil(t, client)
	require.NotNil(t, client.log)
	assert.NotNil(t, client.lister)
	assert.NotNil(t, client.http)
}

func TestCheck_NilClient(t *testing.T) {
	t.Parallel()

	var client *Client

	got, err := client.Check(t.Context(), CheckRequest{Repo: "https://example.com/org/app.git"})
	require.NoError(t, err)
	assert.Equal(t, CheckResult{}, got)
}

func TestCheck_EmptyRefDefaultsToMain(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{{Name: "refs/heads/main", Hash: "aaa"}})
	got, err := client.Check(t.Context(), CheckRequest{Repo: "https://example.com/org/app.git"})
	require.NoError(t, err)
	assert.Equal(t, "main", got.Ref)
	assert.False(t, got.Stale)
}

func TestCheck_TagPolicyKnownCommitIsBaseline(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/tags/v1.2.3", Hash: "abc1111"},
		{Name: "refs/tags/v1.2.4", Hash: "def2222"},
		{Name: "refs/tags/nightly", Hash: "zzz9999"},
	})

	t.Run("empty tag matches selected commit", func(t *testing.T) {
		t.Parallel()

		got, err := client.Check(t.Context(), CheckRequest{
			Repo:       "https://example.com/org/app.git",
			Policy:     semver.PolicyPatch,
			LastCommit: "def2222",
		})
		require.NoError(t, err)
		assert.False(t, got.Stale)
		assert.Equal(t, "v1.2.4", got.Tag)
		assert.Equal(t, "def2222", got.Commit)
	})

	t.Run("non-semver tag matches selected commit", func(t *testing.T) {
		t.Parallel()

		got, err := client.Check(t.Context(), CheckRequest{
			Repo:       "https://example.com/org/app.git",
			Policy:     semver.PolicyPatch,
			LastTag:    "nightly",
			LastCommit: "def2222",
		})
		require.NoError(t, err)
		assert.False(t, got.Stale)
		assert.Equal(t, "v1.2.4", got.Tag)
		assert.Equal(t, "def2222", got.Commit)
	})

	t.Run("patch does not jump past the commit tag", func(t *testing.T) {
		t.Parallel()

		wider := testClient(t, []RemoteRef{
			{Name: "refs/tags/v1.2.3", Hash: "abc1111"},
			{Name: "refs/tags/v1.2.4", Hash: "def2222"},
			{Name: "refs/tags/v1.3.0", Hash: "ghi3333"},
		})
		got, err := wider.Check(t.Context(), CheckRequest{
			Repo:       "https://example.com/org/app.git",
			Policy:     semver.PolicyPatch,
			LastCommit: "abc1111",
		})
		require.NoError(t, err)
		assert.True(t, got.Stale)
		assert.Equal(t, "v1.2.4", got.Tag)
		assert.Equal(t, "def2222", got.Commit)
	})

	t.Run("known commit differs from selected tag", func(t *testing.T) {
		t.Parallel()

		got, err := client.Check(t.Context(), CheckRequest{
			Repo:       "https://example.com/org/app.git",
			Policy:     semver.PolicyPatch,
			LastCommit: "abc1111",
		})
		require.NoError(t, err)
		assert.True(t, got.Stale)
		assert.Equal(t, "v1.2.4", got.Tag)
		assert.Equal(t, "def2222", got.Commit)
	})

	t.Run("non-semver tag and empty commit records highest", func(t *testing.T) {
		t.Parallel()

		got, err := client.Check(t.Context(), CheckRequest{
			Repo:    "https://example.com/org/app.git",
			Policy:  semver.PolicyMajor,
			LastTag: "nightly",
		})
		require.NoError(t, err)
		assert.False(t, got.Stale)
		assert.Equal(t, "v1.2.4", got.Tag)
		assert.Equal(t, "def2222", got.Commit)
	})
}

func TestCheck_MismatchedGitHostUsesLister(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/heads/main", Hash: "abc1111"},
	})
	client.opts.Token = "super-secret"
	called := false
	client.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true

		if strings.Contains(r.Header.Get("Authorization"), "super-secret") {
			t.Errorf("token sent to %s", r.URL.Host)
		}

		return nil, errors.New("git-host probe")
	})}

	got, err := client.Check(t.Context(), CheckRequest{
		Repo:       "https://git.example.com/org/app.git",
		Ref:        "main",
		Host:       "https://evil.example",
		LastCommit: "old",
	})
	require.NoError(t, err)
	assert.False(t, called)
	assert.True(t, got.Stale)
	assert.Equal(t, "abc1111", got.Commit)
}

// TestLookupAPIHostMatch verifies that a git-host origin on the clone host is
// classified by probing it, and that an origin on another host is ignored
// without a probe.
func TestLookupAPIHostMatch(t *testing.T) {
	t.Parallel()

	var probes atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/gitea/api/v1/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":"1.22.0"}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		probes.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})

	client := newDetectClient(t, mux)

	kind, origin, ok := client.lookupAPI(t.Context(), "git.example.com", "https://git.example.com:3000/gitea")
	require.True(t, ok)
	assert.Equal(t, provider.Gitea, kind)
	assert.Equal(t, "git.example.com:3000", origin.Host)

	_, _, ok = client.lookupAPI(t.Context(), "git.example.com", "https://evil.example")
	assert.False(t, ok)
	assert.Zero(t, probes.Load())
}

// TestCheck_stalledAPI verifies that a provider API request that never
// receives a response leaves ls-remote time to resolve the check within the
// Git timeout.
//
// The cases cover an exact ref and a tag policy on github.com, plus an exact
// ref on a self-hosted host named by a git-host label.
func TestCheck_stalledAPI(t *testing.T) {
	t.Parallel()

	refs := []RemoteRef{
		{Name: "refs/heads/main", Hash: "newcommit"},
		{Name: "refs/tags/v1.0.0", Hash: "oldcommit"},
		{Name: "refs/tags/v1.0.1", Hash: "newcommit"},
	}

	tests := []struct {
		name    string
		request CheckRequest
		wantTag string
	}{
		{
			name:    "self-hosted exact ref",
			request: CheckRequest{Repo: "https://git.example.com/org/app.git", Host: "https://git.example.com:3000", LastCommit: "oldcommit"},
		},
		{
			name:    "github.com exact ref",
			request: CheckRequest{Repo: "https://github.com/org/app.git", LastCommit: "oldcommit"},
		},
		{
			name:    "github.com tag policy",
			request: CheckRequest{Repo: "https://github.com/org/app.git", Policy: semver.PolicyPatch, LastTag: "v1.0.0", LastCommit: "oldcommit"},
			wantTag: "v1.0.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var apiRequests atomic.Int32

				nop := zerolog.Nop()
				client := New(&nop, Options{})
				client.lister = stubLister{refs: refs}
				client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					apiRequests.Add(1)
					<-req.Context().Done()

					return nil, req.Context().Err()
				})

				got, err := client.Check(t.Context(), tt.request)
				require.NoError(t, err)
				assert.Positive(t, apiRequests.Load())
				assert.True(t, got.Stale)
				assert.Equal(t, "newcommit", got.Commit)
				assert.Equal(t, tt.wantTag, got.Tag)
			})
		})
	}
}

func TestCheck_TagPolicyNoStampSelectsHighest(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/tags/v1.0.0", Hash: "old"},
		{Name: "refs/tags/v1.2.0", Hash: "new"},
	})

	got, err := client.Check(t.Context(), CheckRequest{
		Repo:   "https://example.com/org/app.git",
		Policy: semver.PolicyMajor,
	})
	require.NoError(t, err)
	assert.False(t, got.Stale)
	assert.Equal(t, "v1.2.0", got.Tag)
	assert.Equal(t, "new", got.Commit)
	assert.Equal(t, kindTag, got.Kind)
}

func TestCheck_TagPolicyNoStampFallsBackToRef(t *testing.T) {
	t.Parallel()

	client := testClient(t, []RemoteRef{
		{Name: "refs/heads/main", Hash: "branchsha"},
		{Name: "refs/tags/nightly", Hash: "nope"},
	})

	got, err := client.Check(t.Context(), CheckRequest{
		Repo:   "https://example.com/org/app.git",
		Ref:    "main",
		Policy: semver.PolicyPatch,
	})
	require.NoError(t, err)
	assert.False(t, got.Stale)
	assert.Equal(t, "branchsha", got.Commit)
	assert.Equal(t, kindBranch, got.Kind)
}

func TestCheck_TagPolicyListError(t *testing.T) {
	t.Parallel()

	client := testClient(t, nil)
	client.lister = stubLister{err: errors.New("ls failed")}

	_, err := client.Check(t.Context(), CheckRequest{
		Repo:   "https://example.com/org/app.git",
		Policy: semver.PolicyPatch,
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "ls-remote tags")
}

// TestRepositoryDiagnosticsAreSanitized verifies that diagnostic logs omit repository credentials while preserving a safe repository URL.
func TestRepositoryDiagnosticsAreSanitized(t *testing.T) {
	t.Parallel()

	repo := "https://user:debug-secret@github.com/org/app.git?token=debug-query#debug-fragment"

	tests := []struct {
		name string
		refs []RemoteRef
		run  func(*Client) error
	}{
		{
			name: "resolve ref",
			refs: []RemoteRef{{Name: "refs/heads/main", Hash: "abc111"}},
			run: func(client *Client) error {
				_, err := client.resolveRef(t.Context(), repo, "main", "")

				return err
			},
		},
		{
			name: "list tags",
			refs: []RemoteRef{{Name: "refs/tags/v1.0.0", Hash: "abc111"}},
			run: func(client *Client) error {
				_, err := client.listTags(t.Context(), repo, "")

				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer

			logger := zerolog.New(&logs)
			client := New(&logger, Options{})
			client.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("API unavailable")
			})}
			client.lister = stubLister{refs: tt.refs}

			require.NoError(t, tt.run(client))
			assert.NotContains(t, logs.String(), "debug-secret")
			assert.NotContains(t, logs.String(), "debug-query")
			assert.NotContains(t, logs.String(), "debug-fragment")
			assert.Contains(t, logs.String(), `"repo":"https://github.com/org/app.git"`)
		})
	}
}

// TestRepositoryErrorsAreSanitized verifies that remote errors omit repository credentials while retaining a safe repository URL.
func TestRepositoryErrorsAreSanitized(t *testing.T) {
	t.Parallel()

	repo := "https://user:error-secret@github.com/org/app.git?token=error-query#error-fragment"
	tests := []struct {
		name string
		run  func(*Client) error
	}{
		{
			name: "resolve ref",
			run: func(client *Client) error {
				_, err := client.resolveRef(t.Context(), repo, "main", "")

				return err
			},
		},
		{
			name: "list tags",
			run: func(client *Client) error {
				_, err := client.listTags(t.Context(), repo, "")

				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := testClient(t, nil)
			client.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("API unavailable")
			})}
			client.lister = stubLister{err: errors.New("remote rejected " + repo)}

			err := tt.run(client)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "https://github.com/org/app.git")
			assert.NotContains(t, err.Error(), "error-secret")
			assert.NotContains(t, err.Error(), "error-query")
			assert.NotContains(t, err.Error(), "error-fragment")
		})
	}
}

func TestClone(t *testing.T) {
	t.Parallel()

	t.Run("nil client", func(t *testing.T) {
		t.Parallel()

		var client *Client

		_, err := client.Clone(t.Context(), "https://example.com/org/app.git", CheckResult{})
		require.ErrorIs(t, err, errCloneFailed)
		assert.ErrorContains(t, err, "client is nil")
	})

	t.Run("checks out local repo", func(t *testing.T) {
		t.Parallel()

		src := initLocalRepo(t)
		dir, err := (&Client{}).Clone(t.Context(), src.dir, CheckResult{
			Commit: src.commit,
			Kind:   kindBranch,
			Ref:    src.branch,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })

		got, err := os.ReadFile(filepath.Join(dir, "README"))
		require.NoError(t, err)
		assert.Equal(t, "hello\n", string(got))
	})

	t.Run("failed clone removes temp dir", func(t *testing.T) {
		t.Parallel()

		_, err := (&Client{}).Clone(t.Context(), filepath.Join(t.TempDir(), "missing.git"), CheckResult{
			Commit: "aaa",
			Kind:   kindBranch,
			Ref:    "main",
		})
		require.ErrorIs(t, err, errCloneFailed)
	})
}

func TestResolveRef(t *testing.T) {
	t.Parallel()

	t.Run("api success", func(t *testing.T) {
		t.Parallel()

		mux := http.NewServeMux()
		mux.HandleFunc("/repos/org/app/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"object": map[string]any{"sha": "apisha", "type": "commit"}})
		})

		client := newDetectClient(t, mux)
		client.lister = stubLister{err: errors.New("list should not run")}

		got, err := client.resolveRef(t.Context(), "https://github.com/org/app.git", "main", "")
		require.NoError(t, err)
		assert.Equal(t, "apisha", got.Hash)
		assert.Equal(t, kindBranch, got.Kind)
	})

	t.Run("api error falls back to ls-remote", func(t *testing.T) {
		t.Parallel()

		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})

		client := newDetectClient(t, mux)
		client.lister = stubLister{refs: []RemoteRef{{Name: "refs/heads/main", Hash: "listed"}}}

		got, err := client.resolveRef(t.Context(), "https://github.com/org/app.git", "main", "")
		require.NoError(t, err)
		assert.Equal(t, "listed", got.Hash)
	})

	t.Run("list error", func(t *testing.T) {
		t.Parallel()

		client := testClient(t, nil)
		client.lister = stubLister{err: errors.New("offline")}

		_, err := client.resolveRef(t.Context(), "https://example.com/org/app.git", "main", "")
		require.Error(t, err)
		assert.ErrorContains(t, err, "ls-remote")
	})
}

func TestListTagsFallbackAndAPI(t *testing.T) {
	t.Parallel()

	t.Run("api success", func(t *testing.T) {
		t.Parallel()

		mux := http.NewServeMux()
		mux.HandleFunc("/repos/org/app/tags", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, []map[string]any{
				{"name": "v1.0.0", "commit": map[string]string{"sha": "aaa"}},
			})
		})

		client := newDetectClient(t, mux)
		client.lister = stubLister{err: errors.New("list should not run")}

		tags, err := client.listTags(t.Context(), "https://github.com/org/app.git", "")
		require.NoError(t, err)
		require.Len(t, tags, 1)
		assert.Equal(t, "v1.0.0", tags[0].Name)
	})

	t.Run("api error falls back to ls-remote", func(t *testing.T) {
		t.Parallel()

		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		})

		client := newDetectClient(t, mux)
		client.lister = stubLister{refs: []RemoteRef{{Name: "refs/tags/v1.0.0", Hash: "listed"}}}

		tags, err := client.listTags(t.Context(), "https://github.com/org/app.git", "")
		require.NoError(t, err)
		require.Len(t, tags, 1)
		assert.Equal(t, "listed", tags[0].Hash)
	})

	t.Run("list error", func(t *testing.T) {
		t.Parallel()

		client := testClient(t, nil)
		client.lister = stubLister{err: errors.New("offline")}

		_, err := client.listTags(t.Context(), "https://example.com/org/app.git", "")
		require.Error(t, err)
		assert.ErrorContains(t, err, "ls-remote tags")
	})
}

func TestWithTimeout(t *testing.T) {
	t.Parallel()

	t.Run("uses client timeout when parent has none", func(t *testing.T) {
		t.Parallel()

		client := &Client{opts: Options{Timeout: 50 * time.Millisecond}}

		ctx, cancel := client.WithTimeout(t.Context())
		defer cancel()

		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		assert.LessOrEqual(t, time.Until(deadline), 50*time.Millisecond)
	})

	t.Run("keeps tighter parent deadline", func(t *testing.T) {
		t.Parallel()

		parent, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer stop()

		client := &Client{opts: Options{Timeout: time.Hour}}

		ctx, cancel := client.WithTimeout(parent)
		defer cancel()

		parentDeadline, ok := parent.Deadline()
		require.True(t, ok)
		gotDeadline, ok := ctx.Deadline()
		require.True(t, ok)
		assert.Equal(t, parentDeadline, gotDeadline)
	})

	t.Run("zero timeout uses default", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := (&Client{}).WithTimeout(t.Context())
		defer cancel()

		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		assert.LessOrEqual(t, time.Until(deadline), defaultGitTimeout)
	})
}

func TestCheckContainer(t *testing.T) {
	t.Parallel()

	t.Run("not associated", func(t *testing.T) {
		t.Parallel()

		c := modelfixture.ContainerWithoutImageInfo(containerfixture.WithImageName("nginx:latest"))

		got, err := CheckContainer(t.Context(), testClient(t, nil), c, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.Equal(t, CheckResult{}, got)
	})

	t.Run("uses repo label and stamp", func(t *testing.T) {
		t.Parallel()

		c := labeledContainer(map[string]string{
			labels.GitRepo:       "https://example.com/org/app.git",
			labels.GitRef:        "main",
			labels.GitLastCommit: "old",
		})

		client := testClient(t, []RemoteRef{{Name: "refs/heads/main", Hash: "newsha"}})
		got, err := CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.True(t, got.Stale)
		assert.Equal(t, "newsha", got.Commit)
	})

	t.Run("invalid policy is fail-closed", func(t *testing.T) {
		t.Parallel()

		c := labeledContainer(map[string]string{
			labels.GitRepo:         "https://example.com/org/app.git",
			labels.GitSemverPolicy: "nightly",
		})

		got, err := CheckContainer(t.Context(), testClient(t, nil), c, gitConfig.Defaults{})
		require.ErrorIs(t, err, semver.ErrInvalidPolicy)
		require.EqualError(t, err, "invalid git semver policy: nightly")
		assert.Equal(t, CheckResult{}, got)
	})

	t.Run("invalid policy label on a mapped image is fail-closed", func(t *testing.T) {
		t.Parallel()

		c := labeledContainer(map[string]string{labels.GitSemverPolicy: "nightly"})
		defaults := gitConfig.Defaults{
			Images: map[string]gitConfig.Image{
				"app:latest": {Repo: "https://example.com/org/app.git", Policy: semver.PolicyPatch},
			},
		}

		got, err := CheckContainer(t.Context(), testClient(t, nil), c, defaults)
		require.ErrorIs(t, err, semver.ErrInvalidPolicy)
		assert.Equal(t, CheckResult{}, got)
	})

	t.Run("invalid git-host is fail-closed", func(t *testing.T) {
		t.Parallel()

		rawHost := "https://user:secret@git.example.com?token=secret=bad"
		c := labeledContainer(map[string]string{
			labels.GitRepo: "https://example.com/org/app.git",
			labels.GitHost: rawHost,
		})

		got, err := CheckContainer(t.Context(), testClient(t, nil), c, gitConfig.Defaults{})
		require.ErrorIs(t, err, provenance.ErrInvalidHost)
		require.EqualError(t, err, "invalid git-host: host=type mappings are not supported")
		assert.NotContains(t, err.Error(), "secret")
		assert.NotContains(t, err.Error(), rawHost)
		assert.Equal(t, CheckResult{}, got)
	})

	t.Run("no stamp is not stale and is remembered", func(t *testing.T) {
		t.Parallel()

		c := labeledContainer(map[string]string{
			labels.GitRepo: "https://example.com/org/app.git",
			labels.GitRef:  "main",
		})

		lister := &mutableLister{refs: []RemoteRef{{Name: "refs/heads/main", Hash: "aaa111"}}}
		client := testClient(t, nil)
		client.lister = lister

		first, err := CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.False(t, first.Stale)
		assert.Equal(t, "aaa111", first.Commit)

		second, err := CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.False(t, second.Stale)

		lister.refs = []RemoteRef{{Name: "refs/heads/main", Hash: "bbb222"}}
		third, err := CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.True(t, third.Stale)
		assert.Equal(t, "bbb222", third.Commit)
	})

	t.Run("oci revision is a baseline", func(t *testing.T) {
		t.Parallel()

		c := labeledImageContainer(map[string]string{
			labels.GitRepo: "https://example.com/org/app.git",
			labels.GitRef:  "main",
		}, "app:latest", ociImageLabels("aaa111", ""))

		client := testClient(t, []RemoteRef{{Name: "refs/heads/main", Hash: "aaa111"}})
		got, err := CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.False(t, got.Stale)

		staleClient := testClient(t, []RemoteRef{{Name: "refs/heads/main", Hash: "bbb222"}})
		stale, err := CheckContainer(t.Context(), staleClient, c, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.True(t, stale.Stale)
		assert.Equal(t, "bbb222", stale.Commit)
	})

	t.Run("git shortsha image tag is a baseline", func(t *testing.T) {
		t.Parallel()

		c := labeledImageContainer(map[string]string{
			labels.GitRepo: "https://example.com/org/app.git",
			labels.GitRef:  "main",
		}, "app:git-aaa111bbbbcc", nil)

		client := testClient(t, []RemoteRef{{Name: "refs/heads/main", Hash: "aaa111bbbbccdddd"}})
		got, err := CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.False(t, got.Stale)

		staleClient := testClient(t, []RemoteRef{{Name: "refs/heads/main", Hash: "bbb222cccc"}})
		stale, err := CheckContainer(t.Context(), staleClient, c, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.True(t, stale.Stale)
		assert.Equal(t, "bbb222cccc", stale.Commit)
	})
}

// TestCheckContainer_Remembered checks containers whose commit is unknown. Each
// one compares against the tip from the last check that found it up to date.
func TestCheckContainer_Remembered(t *testing.T) {
	t.Parallel()

	const (
		older = "aaa1111111"
		newer = "bbb2222222"
	)

	// watcher returns a container that watches ref. Its image has a version
	// label but no commit.
	watcher := func(name, id, image, ref, version string) *container.Container {
		return modelfixture.Container(
			containerfixture.WithName(name),
			containerfixture.WithID(id),
			containerfixture.WithImageName("app:latest"),
			containerfixture.WithImageID(image),
			containerfixture.WithImageLabels(ociImageLabels("", version)),
			containerfixture.WithLabels(map[string]string{
				labels.GitRepo: "https://example.com/org/app.git",
				labels.GitRef:  ref,
			}),
		)
	}

	tests := []struct {
		name string
		// before is the container that the first check sees at the older commit.
		before *container.Container
		// between is checked after the branches advance, or nil.
		between *container.Container
		// after is the container that the last check sees at the newer commit.
		after *container.Container
		want  bool
	}{
		{
			name:    "another container already runs the newer commit",
			before:  watcher("/api", "1", "sha256:old", "main", ""),
			between: composeContainer("web", "worker", "1", newer),
			after:   watcher("/api", "1", "sha256:old", "main", ""),
			want:    true,
		},
		{
			name:   "recreated container still needs the update",
			before: watcher("/api", "1", "sha256:old", "main", ""),
			after:  watcher("/api", "2", "sha256:old", "main", ""),
			want:   true,
		},
		{
			name:   "image has a version but no commit",
			before: watcher("/api", "1", "sha256:old", "main", "1.2.0"),
			after:  watcher("/api", "1", "sha256:old", "main", "1.2.0"),
			want:   true,
		},
		{
			name:   "Compose container was renamed",
			before: composeContainer("web", "api", "1", ""),
			after: modelfixture.ContainerWithoutImageInfo(
				containerfixture.WithName("/renamed"),
				containerfixture.WithLabels(composeContainer("web", "api", "1", "").ContainerInfo().Config.Labels),
			),
			want: true,
		},
		{
			name:   "container was recreated from another image",
			before: watcher("/api", "1", "sha256:old", "main", ""),
			after:  watcher("/api", "2", "sha256:new", "main", ""),
			want:   false,
		},
		{
			name:   "container changes to another branch",
			before: watcher("/api", "1", "sha256:old", "main", ""),
			after:  watcher("/api", "2", "sha256:old", "dev", ""),
			want:   false,
		},
		{
			name:   "first check of another container",
			before: watcher("/api", "1", "sha256:old", "main", ""),
			after:  watcher("/worker", "2", "sha256:old", "main", ""),
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			lister := &mutableLister{refs: nil}
			client := testClient(t, nil)
			client.lister = lister

			// stale reports whether a container is stale while both branches are
			// at the remote commit.
			stale := func(c *container.Container, remote string) bool {
				lister.refs = []RemoteRef{
					{Name: "refs/heads/main", Hash: remote},
					{Name: "refs/heads/dev", Hash: remote},
				}

				result, err := CheckContainer(t.Context(), client, c, gitConfig.Defaults{})
				require.NoError(t, err)

				return result.Stale
			}

			require.False(t, stale(tt.before, older))

			if tt.between != nil {
				require.False(t, stale(tt.between, newer))
			}

			assert.Equal(t, tt.want, stale(tt.after, newer))
			// Finding a container stale must not move its baseline.
			assert.Equal(t, tt.want, stale(tt.after, newer))
		})
	}
}

// TestCheckContainer_ConcurrentFirstChecks checks two first checks of a container
// that run at once while the branch advances. The second one waits for the first
// and then finds the newer commit. A canceled one stops waiting. No lock is left
// once every check has ended.
func TestCheckContainer_ConcurrentFirstChecks(t *testing.T) {
	t.Parallel()

	target := labeledContainer(map[string]string{
		labels.GitRepo: "https://example.com/org/app.git",
		labels.GitRef:  "main",
	})

	synctest.Test(t, func(t *testing.T) {
		client := testClient(t, nil)
		client.lister = &advancingLister{}

		first := make(chan CheckResult, 1)

		go func() {
			result, err := CheckContainer(t.Context(), client, target, gitConfig.Defaults{})
			assert.NoError(t, err)

			first <- result
		}()

		// The first check is now waiting for the remote's slow answer.
		synctest.Wait()

		canceled, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := CheckContainer(canceled, client, target, gitConfig.Defaults{})
		require.ErrorIs(t, err, context.Canceled)

		second, err := CheckContainer(t.Context(), client, target, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.False(t, (<-first).Stale)
		assert.True(t, second.Stale)

		next, err := CheckContainer(t.Context(), client, target, gitConfig.Defaults{})
		require.NoError(t, err)
		assert.True(t, next.Stale)
		assert.Empty(t, client.checking)
	})
}

// TestCheckContainer_FirstCheckWait checks what happens to other checks of a
// container while its first check waits for a slow remote.
func TestCheckContainer_FirstCheckWait(t *testing.T) {
	t.Parallel()

	const timeout = 100 * time.Millisecond

	// watcher returns the container with a commit label, or without one when the
	// commit is empty.
	watcher := func(commit string) *container.Container {
		return labeledContainer(map[string]string{
			labels.GitRepo:       "https://example.com/org/app.git",
			labels.GitRef:        "main",
			labels.GitLastCommit: commit,
		})
	}

	tests := []struct {
		name   string
		commit string
		// wait is how long the other check takes.
		wait    time.Duration
		wantErr error
	}{
		{name: "known commit does not wait", commit: "bbb2222222", wait: 0, wantErr: nil},
		{name: "wait ends at the Git timeout", commit: "", wait: timeout, wantErr: context.DeadlineExceeded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				client := testClient(t, nil)
				client.opts.Timeout = timeout
				client.lister = &advancingLister{}

				var first sync.WaitGroup

				first.Go(func() {
					_, err := CheckContainer(t.Context(), client, watcher(""), gitConfig.Defaults{})
					assert.NoError(t, err)
				})

				synctest.Wait()

				start := time.Now()
				_, err := CheckContainer(t.Context(), client, watcher(tt.commit), gitConfig.Defaults{})
				require.ErrorIs(t, err, tt.wantErr)
				assert.Equal(t, tt.wait, time.Since(start))

				first.Wait()
			})
		})
	}
}

// TestCheckContainer_LostRevision checks a stale container whose image no longer
// shows its commit, for example after its git-SHORT_SHA tag was removed. The
// container is still stale.
func TestCheckContainer_LostRevision(t *testing.T) {
	t.Parallel()

	// watcher returns the container whose image has a revision label, or no commit
	// when the revision is empty.
	watcher := func(revision string) *container.Container {
		return modelfixture.Container(
			containerfixture.WithImageName("app:latest"),
			containerfixture.WithImageID("sha256:old"),
			containerfixture.WithImageLabels(ociImageLabels(revision, "")),
			containerfixture.WithLabels(map[string]string{
				labels.GitRepo: "https://example.com/org/app.git",
				labels.GitRef:  "main",
			}),
		)
	}

	client := testClient(t, []RemoteRef{{Name: "refs/heads/main", Hash: "bbb2222222"}})

	for _, revision := range []string{"aaa1111111", ""} {
		result, err := CheckContainer(t.Context(), client, watcher(revision), gitConfig.Defaults{})
		require.NoError(t, err)
		assert.True(t, result.Stale)
	}
}

// advancingLister lists a main branch that advances after the first request. The
// first request takes a second and returns the older commit. Later requests
// return the newer commit at once.
type advancingLister struct {
	requests atomic.Int32
}

// List returns the main branch at its older or newer commit.
//
// Returns:
//   - []RemoteRef: The main branch.
//   - error: Always nil.
func (l *advancingLister) List(context.Context, string) ([]RemoteRef, error) {
	if l.requests.Add(1) == 1 {
		time.Sleep(time.Second)

		return []RemoteRef{{Name: "refs/heads/main", Hash: "aaa1111111"}}, nil
	}

	return []RemoteRef{{Name: "refs/heads/main", Hash: "bbb2222222"}}, nil
}

type mutableLister struct {
	refs []RemoteRef
}

func (m *mutableLister) List(context.Context, string) ([]RemoteRef, error) {
	return m.refs, nil
}

// labeledContainer returns a container with the given labels that runs
// app:latest. Its image info is missing, so no OCI annotations apply.
//
// Parameters:
//   - containerLabels: Label key to value map.
//
// Returns:
//   - *container.Container: Container built from inspect data.
func labeledContainer(containerLabels map[string]string) *container.Container {
	return labeledImageContainer(containerLabels, "app:latest", nil)
}

// labeledImageContainer returns a container with labels and an image name.
//
// Parameters:
//   - containerLabels: Label key to value map.
//   - imageName: Image reference the container runs.
//   - imageLabels: The image's config labels, or nil when its image info is
//     missing.
//
// Returns:
//   - *container.Container: Container built from inspect data.
func labeledImageContainer(
	containerLabels map[string]string,
	imageName string,
	imageLabels map[string]string,
) *container.Container {
	if imageLabels == nil {
		return modelfixture.ContainerWithoutImageInfo(
			containerfixture.WithLabels(containerLabels),
			containerfixture.WithImageName(imageName),
		)
	}

	return modelfixture.Container(
		containerfixture.WithLabels(containerLabels),
		containerfixture.WithImageName(imageName),
		containerfixture.WithImageLabels(imageLabels),
	)
}

// ociImageLabels returns image labels with optional OCI revision and version
// annotations.
//
// Parameters:
//   - revision: org.opencontainers.image.revision value, or empty.
//   - version: org.opencontainers.image.version value, or empty.
//
// Returns:
//   - map[string]string: Image config labels with those annotations.
func ociImageLabels(revision, version string) map[string]string {
	imageLabels := map[string]string{}
	if revision != "" {
		imageLabels[oci.RevisionLabel] = revision
	}

	if version != "" {
		imageLabels[oci.VersionLabel] = version
	}

	return imageLabels
}

func TestGitHubAPIWithRewrittenClient(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/org/app/git/ref/heads/main", func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))

		writeJSON(w, map[string]any{
			"object": map[string]any{"sha": "apihash", "type": "commit"},
		})
	})
	mux.HandleFunc("/repos/org/app/tags", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, []map[string]any{
			{"name": "v1.0.1", "commit": map[string]string{"sha": "tag1"}},
		})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	nop := zerolog.Nop()
	client := New(&nop, Options{Token: "tok"})
	client.http = srv.Client()

	parsed, err := url.Parse(srv.URL)
	require.NoError(t, err)

	// Hit the test server using getJSON.
	var body struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}

	_, err = client.getJSONPage(t.Context(), srv.URL+"/repos/org/app/git/ref/heads/main", &body, "")
	require.NoError(t, err)
	assert.Equal(t, "apihash", body.Object.SHA)

	tags, ok, err := githubTagsAt(t.Context(), client, srv.URL, "org", "app")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "v1.0.1", tags[0].Name)
	assert.NotEmpty(t, parsed.Host)
}

func githubTagsAt(ctx context.Context, client *Client, base, owner, repo string) ([]RemoteRef, bool, error) {
	endpoint := base + "/repos/" + owner + "/" + repo + "/tags?per_page=100"

	var body []struct {
		Name   string `json:"name"`
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}

	_, err := client.getJSONPage(ctx, endpoint, &body, "")
	if err != nil {
		return nil, false, err
	}

	tags := make([]RemoteRef, 0, len(body))
	for _, tag := range body {
		tags = append(tags, RemoteRef{Name: tag.Name, Hash: tag.Commit.SHA})
	}

	return tags, true, nil
}

func TestSplitRepo(t *testing.T) {
	t.Parallel()

	host, owner, name, ok := splitRepo("https://github.com/org/app.git")
	require.True(t, ok)
	assert.Equal(t, "github.com", host)
	assert.Equal(t, "org", owner)
	assert.Equal(t, "app", name)

	host, owner, name, ok = splitRepo("git@gitlab.com:org/app.git")
	require.True(t, ok)
	assert.Equal(t, "gitlab.com", host)
	assert.Equal(t, "org", owner)
	assert.Equal(t, "app", name)

	host, owner, name, ok = splitRepo("https://gitlab.com/group/sub/repo.git")
	require.True(t, ok)
	assert.Equal(t, "gitlab.com", host)
	assert.Equal(t, "group/sub", owner)
	assert.Equal(t, "repo", name)

	host, owner, name, ok = splitRepo("ssh://git@github.com/org/app.git")
	require.True(t, ok)
	assert.Equal(t, "github.com", host)
	assert.Equal(t, "org", owner)
	assert.Equal(t, "app", name)
}

func TestGitHubRefTriesTagsAfterMissingBranch(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/org/app/git/ref/heads/v1.2.3", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/org/app/git/ref/tags/v1.2.3", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"object": map[string]any{"sha": "tagcommit", "type": "commit"},
		})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	nop := zerolog.Nop()
	client := New(&nop, Options{})
	client.http = rewriteHostClient(srv)

	resolved, found, err := client.githubRef(t.Context(), "github.com", originOf("github.com"), "org", "app", "heads/v1.2.3")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Empty(t, resolved.Hash)

	resolved, found, err = client.githubRef(t.Context(), "github.com", originOf("github.com"), "org", "app", "tags/v1.2.3")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "tagcommit", resolved.Hash)
}

func TestGitHubTagsFollowsLinkHeader(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/org/app/tags", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			writeJSON(w, []map[string]any{
				{"name": "v1.0.1", "commit": map[string]string{"sha": "newer"}},
			})

			return
		}

		w.Header().Set("Link", `<https://api.github.com/repos/org/app/tags?page=2>; rel="next"`)
		writeJSON(w, []map[string]any{
			{"name": "v1.0.0", "commit": map[string]string{"sha": "older"}},
		})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	nop := zerolog.Nop()
	client := New(&nop, Options{})
	client.http = rewriteHostClient(srv)

	tags, ok, err := client.githubTags(t.Context(), "github.com", originOf("github.com"), "org", "app")
	require.NoError(t, err)
	assert.True(t, ok)
	require.Len(t, tags, 2)
	assert.Equal(t, "v1.0.0", tags[0].Name)
	assert.Equal(t, "v1.0.1", tags[1].Name)
}

func rewriteHostClient(srv *httptest.Server) *http.Client {
	base := srv.Client()

	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}

	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = "http"
			cloned.URL.Host = strings.TrimPrefix(srv.URL, "http://")
			cloned.Host = cloned.URL.Host

			return transport.RoundTrip(cloned)
		}),
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
