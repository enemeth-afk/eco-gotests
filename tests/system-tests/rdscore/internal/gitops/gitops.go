// Package gitops provides the runtime git drive for the ZTP firmware scale-out
// scenarios: clone the site-config repository the ArgoCD application tracks, apply
// assertion-guarded transforms, commit and push, and wait for ArgoCD to observe the
// pushed revision. It replaces the manual campaign's worktree/rd/wr/forgejo-doctor
// dance: pushing over the repository's smart HTTP endpoint updates the served refs
// atomically, so no post-push surgery is needed.
package gitops

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/argocd"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// mainBranch is the branch the scenarios commit to.
	mainBranch = "main"
	// remoteName is the git remote the scenarios push to.
	remoteName = "origin"
)

// SiteRepo is a temporary clone of the site-config repository tracked by an ArgoCD
// application, with the credentials and metadata needed to commit and push.
type SiteRepo struct {
	// Repository is the go-git handle of the clone.
	Repository *git.Repository
	// Dir is the local directory of the clone (inside a temporary root the caller owns).
	Dir string
	// SiteDir is the repository-relative directory of the spoke's site config
	// (ArgoCD application path + spoke cluster name).
	SiteDir string
	// remoteURL is the HTTP(S) URL the clone came from.
	remoteURL string
	// branch is the tracked branch.
	branch string
	// auth is the push credential.
	auth *githttp.BasicAuth
	// identity is the commit signature.
	identity *object.Signature
	// lastPushed is set only after the remote acknowledges a successful push.
	lastPushed plumbing.Hash
}

// CloneSiteRepo clones the site-config repository tracked by the given ArgoCD
// application into a subdirectory of root. The repository URL, branch and path are
// discovered from the application's source on the hub.
func CloneSiteRepo(
	apiClient *clients.Settings,
	appName, gitOpsNamespace, spokeName, root string,
	gitUser, gitToken, commitName, commitEmail string,
) (*SiteRepo, error) {
	app, err := argocd.PullApplication(apiClient, appName, gitOpsNamespace)
	if err != nil {
		return nil, fmt.Errorf("failed to pull ArgoCD application %s/%s: %w", gitOpsNamespace, appName, err)
	}

	if app.Definition.Spec.Source == nil {
		return nil, fmt.Errorf("ArgoCD application %s has no source", appName)
	}

	source := app.Definition.Spec.Source

	dir := filepath.Join(root, "site-repo")

	klog.V(4).Infof("cloning %s (branch %s, path %s) into %s",
		source.RepoURL, source.TargetRevision, source.Path, dir)

	// A full (non-shallow) clone is required: go-git pushes from shallow clones can
	// produce packfiles the server cannot index ("unable to migrate objects to
	// permanent storage"), because objects beyond the shallow boundary are missing.
	repo, err := git.PlainClone(dir, false, &git.CloneOptions{
		URL:           source.RepoURL,
		Tags:          git.NoTags,
		ReferenceName: plumbing.ReferenceName("refs/heads/" + source.TargetRevision),
		SingleBranch:  true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to clone %s: %w", source.RepoURL, err)
	}

	return &SiteRepo{
		Repository: repo,
		Dir:        dir,
		SiteDir:    filepath.Join(source.Path, spokeName),
		remoteURL:  source.RepoURL,
		branch:     source.TargetRevision,
		auth: &githttp.BasicAuth{
			Username: gitUser,
			Password: gitToken,
		},
		identity: &object.Signature{
			Name:  commitName,
			Email: commitEmail,
			When:  time.Now(),
		},
	}, nil
}

// ReadFile reads a file from the site directory of the clone.
func (s *SiteRepo) ReadFile(name string) (string, error) {
	content, err := os.ReadFile(filepath.Join(s.Dir, s.SiteDir, name))
	if err != nil {
		return "", fmt.Errorf("failed to read %s from the site repo clone: %w", name, err)
	}

	return string(content), nil
}

// WriteFile writes a file into the site directory of the clone.
func (s *SiteRepo) WriteFile(name, content string) error {
	path := filepath.Join(s.Dir, s.SiteDir, name)

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf("failed to write %s into the site repo clone: %w", name, err)
	}

	return nil
}

// Head returns the currently checked-out commit hash.
func (s *SiteRepo) Head() (string, error) {
	head, err := s.Repository.Head()
	if err != nil {
		return "", fmt.Errorf("failed to resolve HEAD of the site repo clone: %w", err)
	}

	return head.Hash().String(), nil
}

// CommitAndPush stages the given site files, commits them with the configured identity
// and pushes to the tracked branch. It returns the pushed commit hash.
func (s *SiteRepo) CommitAndPush(message string, files ...string) (string, error) {
	worktree, err := s.Repository.Worktree()
	if err != nil {
		return "", fmt.Errorf("failed to open the site repo worktree: %w", err)
	}

	s.logDiffPreview(files)

	for _, file := range files {
		if _, err := worktree.Add(filepath.Join(s.SiteDir, file)); err != nil {
			return "", fmt.Errorf("failed to stage %s: %w", file, err)
		}
	}

	hash, err := worktree.Commit(message, &git.CommitOptions{
		Author: s.identity,
	})
	if err != nil {
		return "", fmt.Errorf("failed to commit %q: %w", message, err)
	}

	klog.V(2).Infof("commit %q -> %s (branch %s)", message, hash.String(), s.branch)

	err = s.Repository.Push(&git.PushOptions{
		RemoteName: remoteName,
		Auth:       s.auth,
		RefSpecs:   []config.RefSpec{config.RefSpec("refs/heads/" + s.branch + ":refs/heads/" + s.branch)},
	})
	if err != nil {
		return "", fmt.Errorf("failed to push commit %s: %w", hash.String(), err)
	}

	s.lastPushed = hash
	klog.V(2).Infof("pushed %s to %s; waiting for ArgoCD to observe it", hash.String(), s.remoteURL)

	return hash.String(), nil
}

// logDiffPreview logs the added and removed lines of the files about to be committed,
// mirroring the manual campaign's staged diff-review discipline.
func (s *SiteRepo) logDiffPreview(files []string) {
	for _, file := range files {
		path := filepath.Join(s.Dir, s.SiteDir, file)

		after, err := os.ReadFile(path)
		if err != nil {
			continue
		}

		preview := diffPreview(s.headFileContent(path), string(after))
		if preview == "" {
			klog.V(2).Infof("commit preview %s: no line-level changes", file)

			continue
		}

		klog.V(2).Infof("commit preview %s:\n%s", file, preview)
	}
}

// headFileContent returns the file content at HEAD ("" when unreadable or new).
func (s *SiteRepo) headFileContent(path string) string {
	head, err := s.Repository.Head()
	if err != nil {
		return ""
	}

	commit, err := s.Repository.CommitObject(head.Hash())
	if err != nil {
		return ""
	}

	tree, err := commit.Tree()
	if err != nil {
		return ""
	}

	treeFile, err := tree.File(path)
	if err != nil {
		return ""
	}

	reader, err := treeFile.Blob.Reader()
	if err != nil {
		return ""
	}

	defer func() {
		_ = reader.Close()
	}()

	content, err := io.ReadAll(reader)
	if err != nil {
		return ""
	}

	return string(content)
}

// diffPreview renders a coarse unified-diff-style preview of the changes (added lines
// prefixed with "+", removed lines with "-"; order of added lines preserved).
func diffPreview(before, after string) string {
	beforeCounts := make(map[string]int)

	for _, line := range strings.Split(before, "\n") {
		beforeCounts[line]++
	}

	var preview []string

	for _, line := range strings.Split(after, "\n") {
		if beforeCounts[line] > 0 {
			beforeCounts[line]--

			continue
		}

		preview = append(preview, "+"+line)
	}

	for _, line := range strings.Split(before, "\n") {
		if beforeCounts[line] > 0 {
			beforeCounts[line]--

			preview = append(preview, "-"+line)
		}
	}

	if len(preview) > 60 {
		preview = append(preview[:60], fmt.Sprintf("... (%d more changed lines)", len(preview)-60))
	}

	return strings.Join(preview, "\n")
}

// HasPushed reports whether this scenario has published changes to roll back.
func (s *SiteRepo) HasPushed() bool {
	return s != nil && !s.lastPushed.IsZero()
}

// Rollback rewinds only the remote tip this scenario last pushed. The lease is
// checked by go-git as part of the push and the ref update also carries the old SHA.
func (s *SiteRepo) Rollback(sha string) error {
	if !s.HasPushed() || !plumbing.IsHash(sha) || plumbing.NewHash(sha).IsZero() {
		return fmt.Errorf("rollback requires a successful scenario push and a valid baseline SHA")
	}

	ref := "refs/heads/" + s.branch
	err := s.Repository.Push(&git.PushOptions{
		RemoteName:        remoteName,
		Auth:              s.auth,
		RefSpecs:          []config.RefSpec{config.RefSpec("+" + sha + ":" + ref)},
		RequireRemoteRefs: []config.RefSpec{config.RefSpec(s.lastPushed.String() + ":" + ref)},
	})
	if err != nil {
		return fmt.Errorf("rollback of %s to %s refused or failed (expected remote tip %s): %w",
			s.branch, sha, s.lastPushed, err)
	}

	s.lastPushed = plumbing.ZeroHash

	return nil
}

// syncRevision requests one operation without changing the app's sync policy.
// The resource-version precondition prevents stealing a concurrently queued operation.
func syncRevision(ctx context.Context, apiClient client.Client, app *argocdtypes.Application, sha string) error {
	updated := app.DeepCopy()
	updated.Operation = &argocdtypes.Operation{
		Sync: &argocdtypes.SyncOperation{Revision: sha},
	}

	return apiClient.Patch(ctx, updated, client.MergeFromWithOptions(app, client.MergeFromWithOptimisticLock{}))
}

func revisionSynced(app *argocdtypes.Application, sha string) bool {
	op := app.Status.OperationState

	return app.Operation == nil && app.Status.Sync.Revision == sha && app.Status.Sync.Status == "Synced" &&
		op != nil && op.Phase == "Succeeded" && op.SyncResult != nil && op.SyncResult.Revision == sha
}

// WaitForRevisionSynced requests a sync of sha when the application is idle, and waits
// for that revision's successful operation and Synced comparison status.
func WaitForRevisionSynced(
	apiClient *clients.Settings,
	appName, gitOpsNamespace, sha string,
	timeout, interval time.Duration,
) error {
	if err := apiClient.AttachScheme(argocdtypes.AddToScheme); err != nil {
		return fmt.Errorf("register ArgoCD Application API: %w", err)
	}

	return waitForRevisionSynced(apiClient.Client, client.ObjectKey{Namespace: gitOpsNamespace, Name: appName},
		sha, timeout, interval)
}

func waitForRevisionSynced(apiClient client.Client, key client.ObjectKey, sha string, timeout, interval time.Duration) error {
	requested := false
	lastState := "application not read"

	err := wait.PollUntilContextTimeout(context.Background(), interval, timeout, true, func(ctx context.Context) (bool, error) {
		app := &argocdtypes.Application{}
		if err := apiClient.Get(ctx, key, app); err != nil {
			return false, fmt.Errorf("read Application: %w", err)
		}

		if revisionSynced(app, sha) {
			return true, nil
		}

		op := app.Status.OperationState
		lastState = fmt.Sprintf("comparison revision %s, status %s", app.Status.Sync.Revision, app.Status.Sync.Status)

		if op != nil {
			lastState += fmt.Sprintf(", operation phase %s", op.Phase)

			if requested && op.Operation.Sync != nil && op.Operation.Sync.Revision == sha &&
				(op.Phase == "Failed" || op.Phase == "Error") {
				return false, fmt.Errorf("sync operation %s: %s", op.Phase, op.Message)
			}
		}

		if requested || app.Operation != nil || (op != nil && (op.Phase == "Running" || op.Phase == "Terminating")) {
			return false, nil
		}

		if err := syncRevision(ctx, apiClient, app, sha); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil // Re-read the app, including any newly queued operation.
			}

			return false, fmt.Errorf("request one-shot sync: %w", err)
		}

		requested = true

		return false, nil
	})
	if err != nil {
		return fmt.Errorf("ArgoCD application %s did not sync %s (%s): %w", key, sha, lastState, err)
	}

	return nil
}

// CurrentAppRevision returns the revision the ArgoCD application currently reports as
// synced, together with its sync and health status.
func CurrentAppRevision(
	apiClient *clients.Settings, appName, gitOpsNamespace string,
) (revision, syncStatus, healthStatus string, err error) {
	app, err := argocd.PullApplication(apiClient, appName, gitOpsNamespace)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to pull ArgoCD application %s/%s: %w", gitOpsNamespace, appName, err)
	}

	return app.Definition.Status.Sync.Revision,
		string(app.Definition.Status.Sync.Status),
		string(app.Definition.Status.Health.Status),
		nil
}
