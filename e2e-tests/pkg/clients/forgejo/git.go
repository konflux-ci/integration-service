package forgejo

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v4"
	gomega "github.com/onsi/gomega"
)

// CreateBranch creates a new branch in a Forgejo repository.
// projectID must be "owner/repo".
func (fc *ForgejoClient) CreateBranch(projectID, newBranchName, baseBranch string) error {
	owner, repo := splitProjectID(projectID)

	opts := forgejo.CreateBranchOption{
		BranchName:    newBranchName,
		OldBranchName: baseBranch,
	}

	_, resp, err := fc.client.CreateBranch(owner, repo, opts)
	if err != nil {
		return fc.httpError(resp, fmt.Errorf("failed to create branch %s in project %s: %w", newBranchName, projectID, err))
	}
	if resp != nil && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("unexpected status code when creating branch %s: %d", newBranchName, resp.StatusCode)
	}

	gomega.Eventually(func() bool {
		exists, err := fc.ExistsBranch(projectID, newBranchName)
		if err != nil {
			return false
		}
		return exists
	}, 2*time.Minute, 2*time.Second).Should(gomega.BeTrue())

	return nil
}

// ExistsBranch reports whether a branch exists in a Forgejo repository.
func (fc *ForgejoClient) ExistsBranch(projectID, branchName string) (bool, error) {
	owner, repo := splitProjectID(projectID)

	_, resp, err := fc.client.GetRepoBranch(owner, repo, branchName)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, fc.httpError(resp, err)
	}
	return true, nil
}

// DeleteBranch deletes a branch from a Forgejo repository.
func (fc *ForgejoClient) DeleteBranch(projectID, branchName string) error {
	owner, repo := splitProjectID(projectID)

	_, resp, err := fc.client.DeleteRepoBranch(owner, repo, branchName)
	if err != nil {
		return fc.httpError(resp, fmt.Errorf("failed to delete branch %s: %w", branchName, err))
	}
	return nil
}

// GetPullRequests lists open pull requests in a repository.
func (fc *ForgejoClient) GetPullRequests(projectID string) ([]*forgejo.PullRequest, error) {
	owner, repo := splitProjectID(projectID)

	opts := forgejo.ListPullRequestsOptions{
		State: forgejo.StateOpen,
		ListOptions: forgejo.ListOptions{
			Page:     1,
			PageSize: 100,
		},
	}

	prs, resp, err := fc.client.ListRepoPullRequests(owner, repo, opts)
	if err != nil {
		return nil, fc.httpError(resp, err)
	}
	return prs, nil
}

// CreatePullRequest creates a new pull request.
func (fc *ForgejoClient) CreatePullRequest(projectID, title, body, head, base string) (*forgejo.PullRequest, error) {
	owner, repo := splitProjectID(projectID)

	opts := forgejo.CreatePullRequestOption{
		Title: title,
		Body:  body,
		Head:  head,
		Base:  base,
	}

	pr, resp, err := fc.client.CreatePullRequest(owner, repo, opts)
	if err != nil {
		return nil, fc.httpError(resp, fmt.Errorf("failed to create pull request: %w", err))
	}
	return pr, nil
}

// MergePullRequest merges a pull request.
func (fc *ForgejoClient) MergePullRequest(projectID string, prNumber int64) (*forgejo.PullRequest, error) {
	owner, repo := splitProjectID(projectID)

	opts := forgejo.MergePullRequestOption{
		Style: forgejo.MergeStyleMerge,
	}

	success, resp, err := fc.client.MergePullRequest(owner, repo, prNumber, opts)
	if err != nil {
		return nil, fc.httpError(resp, fmt.Errorf("failed to merge pull request: %w", err))
	}
	if !success {
		return nil, fmt.Errorf("merge was not successful")
	}

	pr, resp, err := fc.client.GetPullRequest(owner, repo, prNumber)
	if err != nil {
		return nil, fc.httpError(resp, fmt.Errorf("failed to get merged pull request: %w", err))
	}
	return pr, nil
}

// UpdatePullRequestBranch updates a pull request branch (merge base into PR branch).
func (fc *ForgejoClient) UpdatePullRequestBranch(projectID string, prNumber int64) error {
	owner, repo := splitProjectID(projectID)

	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d/update", strings.TrimSuffix(fc.apiURL, "/"), owner, repo, prNumber)
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		return fmt.Errorf("failed to create request for updating PR branch #%d: %w", prNumber, err)
	}
	req.Header.Set("Authorization", "token "+fc.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to update pull request branch for PR #%d: %w", prNumber, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("unexpected status code when updating PR branch #%d: %d: %s", prNumber, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

// ClosePullRequest closes a pull request without merging.
func (fc *ForgejoClient) ClosePullRequest(projectID string, prNumber int64) error {
	owner, repo := splitProjectID(projectID)

	state := forgejo.StateClosed
	opts := forgejo.EditPullRequestOption{
		State: &state,
	}

	_, resp, err := fc.client.EditPullRequest(owner, repo, prNumber, opts)
	if err != nil {
		return fc.httpError(resp, fmt.Errorf("failed to close pull request %d: %w", prNumber, err))
	}
	return nil
}

// CreateFile creates a new file in a repository.
func (fc *ForgejoClient) CreateFile(projectID, pathToFile, content, branchName string) (*forgejo.FileResponse, error) {
	owner, repo := splitProjectID(projectID)

	opts := forgejo.CreateFileOptions{
		FileOptions: forgejo.FileOptions{
			Message:    "e2e test commit message",
			BranchName: branchName,
		},
		Content: base64.StdEncoding.EncodeToString([]byte(content)),
	}

	fileResp, resp, err := fc.client.CreateFile(owner, repo, pathToFile, opts)
	if err != nil {
		return nil, fc.httpError(resp, fmt.Errorf("failed to create file %s: %w", pathToFile, err))
	}
	return fileResp, nil
}

// GetFile returns decoded file contents and metadata for a path on a branch.
func (fc *ForgejoClient) GetFile(projectID, pathToFile, branchName string) (string, *forgejo.ContentsResponse, error) {
	owner, repo := splitProjectID(projectID)

	cr, resp, err := fc.client.GetContents(owner, repo, branchName, pathToFile)
	if err != nil {
		return "", nil, fc.httpError(resp, fmt.Errorf("failed to get file %s: %w", pathToFile, err))
	}
	if cr == nil || cr.Content == nil {
		return "", cr, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(*cr.Content))
	if err != nil {
		return "", nil, fmt.Errorf("failed to decode file content: %w", err)
	}
	return string(decoded), cr, nil
}

// DeleteWebhooks deletes the first repo webhook whose URL contains clusterAppDomain.
func (fc *ForgejoClient) DeleteWebhooks(projectID, clusterAppDomain string) error {
	if clusterAppDomain == "" {
		return fmt.Errorf("clusterAppDomain is empty")
	}

	owner, repo := splitProjectID(projectID)

	hooks, resp, err := fc.client.ListRepoHooks(owner, repo, forgejo.ListHooksOptions{})
	if err != nil {
		return fc.httpError(resp, fmt.Errorf("failed to list webhooks: %w", err))
	}

	for _, hook := range hooks {
		if hook.Config == nil {
			continue
		}
		if urlStr, ok := hook.Config["url"]; ok && strings.Contains(urlStr, clusterAppDomain) {
			resp, err := fc.client.DeleteRepoHook(owner, repo, hook.ID)
			if err != nil {
				return fc.httpError(resp, fmt.Errorf("failed to delete webhook (ID: %d): %w", hook.ID, err))
			}
			break
		}
	}
	return nil
}

// ForkRepository creates a fork of sourceProjectID as targetProjectID using Forgejo's native
// fork API. Unlike MigrateRepo (which queues an async clone job that is unreliable when source
// and target are on the same Codeberg instance), CreateFork shares the object store with the
// source and is ready immediately — no polling required.
func (fc *ForgejoClient) ForkRepository(sourceProjectID, targetProjectID string) (*forgejo.Repository, error) {
	sourceOwner, sourceRepo := splitProjectID(sourceProjectID)
	targetOwner, targetRepo := splitProjectID(targetProjectID)

	// Codeberg intermittently returns transient 500s on repo writes
	// (STONEINTG-1952), so retry the fork creation on 5xx.
	forkedRepo, resp, err := fc.createForkWithRetry(sourceOwner, sourceRepo, targetOwner, targetRepo)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusConflict {
			// Forgejo enforces one fork per org per source repo. A stale fork from a
			// previous test run exists under a different name. Find and delete it, then
			// retry so the fork lands at the requested targetRepo name — callers depend on
			// the name being correct for branch creation and cleanup.
			prefix := targetOwner + "/"
			deleted := false
			for page := 1; !deleted; page++ {
				forks, _, listErr := fc.client.ListForks(sourceOwner, sourceRepo, forgejo.ListForksOptions{
					ListOptions: forgejo.ListOptions{Page: page, PageSize: 100},
				})
				if listErr != nil {
					return nil, fmt.Errorf("fork of %s already exists in %s but failed to list forks: %w", sourceProjectID, targetOwner, listErr)
				}
				if len(forks) == 0 {
					break
				}
				for _, f := range forks {
					if strings.HasPrefix(f.FullName, prefix) {
						staleName := strings.TrimPrefix(f.FullName, prefix)
						if delErr := fc.DeleteRepository(targetOwner + "/" + staleName); delErr != nil {
							return nil, fmt.Errorf("failed to delete stale fork %s: %w", f.FullName, delErr)
						}
						deleted = true
						break
					}
				}
				if len(forks) < 100 {
					break
				}
			}
			if !deleted {
				return nil, fmt.Errorf("fork of %s conflicts in %s but no matching fork found in fork list", sourceProjectID, targetOwner)
			}
			// Retry now that the stale fork is gone. A Codeberg 5xx here would
			// otherwise fail BeforeAll and skip the whole suite (STONEINTG-1952),
			// so retry it as well.
			forkedRepo, retryResp, retryErr := fc.createForkWithRetry(sourceOwner, sourceRepo, targetOwner, targetRepo)
			if retryErr != nil {
				return nil, fc.httpError(retryResp, fmt.Errorf("error forking project %s to %s after removing stale fork: %w", sourceProjectID, targetProjectID, retryErr))
			}
			return forkedRepo, nil
		}
		return nil, fc.httpError(resp, fmt.Errorf("error forking project %s to %s: %w", sourceProjectID, targetProjectID, err))
	}
	return forkedRepo, nil
}

// createForkWithRetry calls CreateFork, retrying with backoff on 5xx responses.
func (fc *ForgejoClient) createForkWithRetry(sourceOwner, sourceRepo, targetOwner, targetRepo string) (*forgejo.Repository, *forgejo.Response, error) {
	var (
		forkedRepo *forgejo.Repository
		resp       *forgejo.Response
		err        error
	)
	resp, err = fc.retryOnServerError(func() (*forgejo.Response, error) {
		var createErr error
		forkedRepo, resp, createErr = fc.client.CreateFork(sourceOwner, sourceRepo, forgejo.CreateForkOption{
			Organization: &targetOwner,
			Name:         &targetRepo,
		})
		return resp, createErr
	})
	return forkedRepo, resp, err
}

// DeleteRepository deletes a repository. A 404 is treated as success: there is
// nothing to delete. 5xx responses are retried with backoff because Codeberg
// intermittently returns transient 500s on repo writes (STONEINTG-1952).
func (fc *ForgejoClient) DeleteRepository(projectID string) error {
	owner, repo := splitProjectID(projectID)

	resp, err := fc.retryOnServerError(func() (*forgejo.Response, error) {
		return fc.client.DeleteRepo(owner, repo)
	})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil
		}
		return fc.httpError(resp, fmt.Errorf("failed to delete repository %s: %w", projectID, err))
	}
	return nil
}

// statusCodeOf returns resp's HTTP status code, or 0 when resp is nil.
func statusCodeOf(resp *forgejo.Response) int {
	if resp == nil || resp.Response == nil {
		return 0
	}
	return resp.StatusCode
}

// httpError enriches err with the HTTP status code and the request method and
// path from resp. Codeberg blanks error response bodies for non-admin callers (Forgejo
// services/context/api.go), so a server-side 500 surfaces as an empty error
// that is indistinguishable from any other failure; the status and request
// details are the remaining diagnosable signal (STONEINTG-1952). The SDK error
// message itself (which carries the response body when one is present) is
// preserved via %w.
func (fc *ForgejoClient) httpError(resp *forgejo.Response, err error) error {
	if err == nil {
		return nil
	}
	if resp == nil || resp.Response == nil || resp.Request == nil {
		return err
	}
	return fmt.Errorf("HTTP %d %s %s: %w", resp.StatusCode, resp.Request.Method, resp.Request.URL.Path, err)
}

// serverErrorRetryAttempts is the number of attempts made when a Forgejo API
// call fails with a 5xx HTTP status.
const serverErrorRetryAttempts = 3

// serverErrorRetryBackoff is the base delay between 5xx retries; it is
// multiplied by the attempt number (2s, 4s, ...). It is a variable so tests
// can shorten it.
var serverErrorRetryBackoff = 2 * time.Second

// retryOnServerError calls fn and retries it with backoff while it fails with a
// 5xx HTTP status. Non-5xx errors (including 4xx) are returned immediately.
func (fc *ForgejoClient) retryOnServerError(fn func() (*forgejo.Response, error)) (*forgejo.Response, error) {
	var resp *forgejo.Response
	var err error
	for attempt := 1; attempt <= serverErrorRetryAttempts; attempt++ {
		resp, err = fn()
		if err == nil {
			return resp, nil
		}
		if statusCodeOf(resp) < http.StatusInternalServerError {
			return resp, err
		}
		if attempt < serverErrorRetryAttempts {
			time.Sleep(time.Duration(attempt) * serverErrorRetryBackoff)
		}
	}
	return resp, err
}

// DeleteRepositoryIfExists deletes a repository if it exists.
func (fc *ForgejoClient) DeleteRepositoryIfExists(projectID string) error {
	owner, repo := splitProjectID(projectID)

	_, resp, err := fc.client.GetRepo(owner, repo)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil
		}
		return fc.httpError(resp, fmt.Errorf("error checking if repository exists: %w", err))
	}
	return fc.DeleteRepository(projectID)
}

// GetCommitStatusConclusion waits for a commit status whose context contains statusName and returns its state string.
func (fc *ForgejoClient) GetCommitStatusConclusion(statusName, projectID, commitSHA string, prNumber int64) string {
	_ = prNumber
	owner, repo := splitProjectID(projectID)
	var matchingStatus *forgejo.CombinedStatus
	timeout := time.Minute * 10

	gomega.Eventually(func() bool {
		combinedStatus, _, err := fc.client.GetCombinedStatus(owner, repo, commitSHA)
		if err != nil {
			return false
		}
		for _, status := range combinedStatus.Statuses {
			if strings.Contains(status.Context, statusName) {
				matchingStatus = combinedStatus
				return true
			}
		}
		return false
	}, timeout, 2*time.Second).Should(gomega.BeTrue(),
		fmt.Sprintf("timed out waiting for the PaC commit status to appear for %s", commitSHA))

	gomega.Eventually(func() bool {
		combinedStatus, _, err := fc.client.GetCombinedStatus(owner, repo, commitSHA)
		if err != nil {
			return false
		}
		for _, status := range combinedStatus.Statuses {
			if strings.Contains(status.Context, statusName) {
				if status.State != forgejo.StatusPending {
					matchingStatus = combinedStatus
					return true
				}
				return false
			}
		}
		return false
	}, timeout, 2*time.Second).Should(gomega.BeTrue(),
		fmt.Sprintf("timed out waiting for the PaC commit status to be completed for %s", commitSHA))

	if matchingStatus == nil {
		return ""
	}
	for _, status := range matchingStatus.Statuses {
		if strings.Contains(status.Context, statusName) {
			return string(status.State)
		}
	}
	return ""
}

func splitProjectID(projectID string) (string, string) {
	parts := strings.SplitN(projectID, "/", 2)
	if len(parts) != 2 {
		return projectID, ""
	}
	return parts[0], parts[1]
}
