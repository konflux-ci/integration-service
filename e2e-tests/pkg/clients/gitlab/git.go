package gitlab

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/onsi/gomega"
	"gitlab.com/gitlab-org/api/client-go/v2"
)

// GitLab pre-receive hooks surface 5xx wrapped in a 4xx; RetryTransport's status-code check misses it.
func isGitlabTransientError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Internal API error") ||
		strings.Contains(msg, "504 Gateway Timeout")
}

func (gc *GitlabClient) createBranchWithRetry(projectID string, opt *gitlab.CreateBranchOptions) (*gitlab.Response, error) {
	const maxAttempts = 5
	const baseDelay = 2 * time.Second
	var resp *gitlab.Response
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		_, resp, err = gc.client.Branches.CreateBranch(projectID, opt)
		if err == nil {
			return resp, nil
		}
		if resp != nil && resp.StatusCode == http.StatusConflict {
			return resp, err
		}
		if !isGitlabTransientError(err) || attempt == maxAttempts {
			return resp, err
		}
		delay := baseDelay * time.Duration(1<<(attempt-1))
		fmt.Printf("[gitlab-retry] CreateBranch attempt %d/%d: %v; retrying in %s\n",
			attempt, maxAttempts, err, delay)
		time.Sleep(delay)
	}
	return resp, err
}

// CreateBranch creates a new branch in a GitLab project with the given projectID and newBranchName
func (gc *GitlabClient) CreateBranch(projectID, newBranchName, defaultBranch string) error {
	// Prepare the branch creation request
	branchOpts := &gitlab.CreateBranchOptions{
		Branch: gitlab.Ptr(newBranchName),
		Ref:    gitlab.Ptr(defaultBranch),
	}

	// Perform the branch creation
	_, err := gc.createBranchWithRetry(projectID, branchOpts)
	if err != nil {
		return fmt.Errorf("failed to create branch %s in project %s: %w", newBranchName, projectID, err)
	}

	// Wait for the branch to actually exist
	gomega.Eventually(func(gm gomega.Gomega) {
		exist, err := gc.ExistsBranch(projectID, newBranchName)
		gm.Expect(err).NotTo(gomega.HaveOccurred())
		gm.Expect(exist).To(gomega.BeTrue())

	}, 2*time.Minute, 2*time.Second).Should(gomega.Succeed())

	return nil
}

// ExistsBranch checks if a branch exists in a specified GitLab repository.
func (gc *GitlabClient) ExistsBranch(projectID, branchName string) (bool, error) {

	_, _, err := gc.client.Branches.GetBranch(projectID, branchName)
	if err == nil {
		return true, nil
	}
	if err, ok := err.(*gitlab.ErrorResponse); ok && err.Response.StatusCode == 404 {
		return false, nil
	}
	return false, err
}

// DeleteBranch deletes a branch by its name and project ID
func (gc *GitlabClient) DeleteBranch(projectID, branchName string) error {

	_, err := gc.client.Branches.DeleteBranch(projectID, branchName)
	if err != nil {
		return fmt.Errorf("failed to delete branch %s: %v", branchName, err)
	}

	fmt.Printf("Deleted branch: %s", branchName)

	return nil
}

// CreateGitlabNewBranch creates a new branch
func (gc *GitlabClient) CreateGitlabNewBranch(projectID, branchName, sha, baseBranch string) error {

	// If sha is not provided, get the latest commit from the base branch
	if sha == "" {
		commit, _, err := gc.client.Commits.GetCommit(projectID, baseBranch, &gitlab.GetCommitOptions{})
		if err != nil {
			return fmt.Errorf("failed to get latest commit from base branch: %v", err)
		}
		sha = commit.ID
	}

	opt := &gitlab.CreateBranchOptions{
		Branch: &branchName,
		Ref:    &sha,
	}
	resp, err := gc.createBranchWithRetry(projectID, opt)
	if err != nil {
		// Check if the error is due to the branch already existing
		if resp != nil && resp.StatusCode == http.StatusConflict {
			return fmt.Errorf("branch '%s' already exists", branchName)
		}
		return fmt.Errorf("failed to create branch '%s': %v", branchName, err)
	}

	return nil
}

// GetMergeRequests returns a list of all MergeRequests in a given project ID and repository name
func (gc *GitlabClient) GetMergeRequests(projectId string) ([]*gitlab.BasicMergeRequest, error) {

	listMRsOptions := &gitlab.ListProjectMergeRequestsOptions{
		State: gitlab.Ptr("opened"), // Filter for only open merge requests
		ListOptions: gitlab.ListOptions{
			Page:    1,
			PerPage: 100,
		},
	}
	// Get merge requests for the specific group
	mergeRequests, _, err := gc.client.MergeRequests.ListProjectMergeRequests(projectId, listMRsOptions)
	if err != nil {
		return nil, err
	}

	return mergeRequests, nil
}

// CreateMergeRequest creates a merge request in the given GitLab project from sourceBranch to targetBranch
func (gc *GitlabClient) CreateMergeRequest(projectID, title, description, sourceBranch, targetBranch string) (*gitlab.MergeRequest, error) {
	mr, _, err := gc.client.MergeRequests.CreateMergeRequest(projectID, &gitlab.CreateMergeRequestOptions{
		Title:              gitlab.Ptr(title),
		Description:        gitlab.Ptr(description),
		SourceBranch:       gitlab.Ptr(sourceBranch),
		TargetBranch:       gitlab.Ptr(targetBranch),
		RemoveSourceBranch: gitlab.Ptr(false),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create MR in projectID %s from branch %s to %s: %v", projectID, sourceBranch, targetBranch, err)
	}
	return mr, nil
}

// GetProjectNumericID returns the numeric ID of the given GitLab project
func (gc *GitlabClient) GetProjectNumericID(projectID string) (int64, error) {
	project, _, err := gc.client.Projects.GetProject(projectID, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to get GitLab project %s: %v", projectID, err)
	}
	return project.ID, nil
}

// GetBranchCommitSHA returns the commit SHA of the given branch in the GitLab project
func (gc *GitlabClient) GetBranchCommitSHA(projectID, branchName string) (string, error) {
	branch, _, err := gc.client.Branches.GetBranch(projectID, branchName)
	if err != nil {
		return "", fmt.Errorf("failed to get GitLab branch %s in projectID %s: %v", branchName, projectID, err)
	}
	if branch.Commit == nil || branch.Commit.ID == "" {
		return "", fmt.Errorf("GitLab branch %s in projectID %s has no commit SHA", branchName, projectID)
	}
	return branch.Commit.ID, nil
}

// CloseMergeRequest closes merge request in Gitlab repo by given MR IID
func (gc *GitlabClient) CloseMergeRequest(projectID string, mergeRequestIID int64) error {
	if mergeRequestIID == 0 {
		return nil
	}

	// Get merge requests using Gitlab client
	_, _, err := gc.client.MergeRequests.GetMergeRequest(projectID, mergeRequestIID, nil)
	if err != nil {
		return fmt.Errorf("failed to get MR of IID %d in projectID %s, %v", mergeRequestIID, projectID, err)
	}

	_, _, err = gc.client.MergeRequests.UpdateMergeRequest(projectID, mergeRequestIID, &gitlab.UpdateMergeRequestOptions{
		StateEvent: gitlab.Ptr("close"),
	})
	if err != nil {
		return fmt.Errorf("failed to close MR of IID %d in projectID %s, %v", mergeRequestIID, projectID, err)
	}

	return nil
}

// DeleteWebhooksByURL deletes all webhooks in a GitLab repo whose URL contains
// urlSubstring. Paginates through all pages (100 per page) to handle repos with
// many webhooks. Used in BeforeAll to remove stale PAC-managed webhooks so PAC
// can register a fresh one with the correct per-run HMAC token, without
// affecting any non-matching webhooks on the shared test repo.
func (gc *GitlabClient) DeleteWebhooksByURL(projectID, urlSubstring string) error {
	if urlSubstring == "" {
		return fmt.Errorf("urlSubstring must not be empty")
	}
	opts := &gitlab.ListProjectHooksOptions{ListOptions: gitlab.ListOptions{PerPage: 100, Page: 1}}
	for {
		webhooks, resp, err := gc.client.Projects.ListProjectHooks(projectID, opts)
		if err != nil {
			return fmt.Errorf("failed to list project hooks for project id: %s: %v", projectID, err)
		}
		for _, webhook := range webhooks {
			if strings.Contains(webhook.URL, urlSubstring) {
				if _, err := gc.client.Projects.DeleteProjectHook(projectID, webhook.ID); err != nil {
					return fmt.Errorf("failed to delete webhook (ID: %d): %v", webhook.ID, err)
				}
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return nil
}

// DeleteWebhooks deletes webhooks in Gitlab repo by given project ID,
// and if the webhook URL contains the cluster's domain name.
func (gc *GitlabClient) DeleteWebhooks(projectID, clusterAppDomain string) error {

	// Check if clusterAppDomain is empty returns error, else continue
	if clusterAppDomain == "" {
		return fmt.Errorf("Framework.ClusterAppDomain is empty")
	}

	// List project hooks
	webhooks, _, err := gc.client.Projects.ListProjectHooks(projectID, nil)
	if err != nil {
		return fmt.Errorf("failed to list project hooks for project id: %s with error: %v", projectID, err)
	}

	// Delete matching webhooks
	for _, webhook := range webhooks {
		if strings.Contains(webhook.URL, clusterAppDomain) {
			if _, err := gc.client.Projects.DeleteProjectHook(projectID, webhook.ID); err != nil {
				return fmt.Errorf("failed to delete webhook (ID: %d): %v", webhook.ID, err)
			}
			break
		}
	}

	return nil
}

func (gc *GitlabClient) CreateFile(projectId, pathToFile, fileContent, branchName string) (*gitlab.FileInfo, error) {
	opts := &gitlab.CreateFileOptions{
		Branch:        gitlab.Ptr(branchName),
		Content:       &fileContent,
		CommitMessage: gitlab.Ptr("e2e test commit message"),
	}

	file, resp, err := gc.client.RepositoryFiles.CreateFile(projectId, pathToFile, opts)
	if resp.StatusCode != 201 || err != nil {
		return nil, fmt.Errorf("error when creating file contents: response (%v) and error: %v", resp, err)
	}

	return file, nil
}

func (gc *GitlabClient) GetFileMetaData(projectID, pathToFile, branchName string) (*gitlab.File, error) {
	metadata, _, err := gc.client.RepositoryFiles.GetFileMetaData(projectID, pathToFile, gitlab.Ptr(gitlab.GetFileMetaDataOptions{Ref: gitlab.Ptr(branchName)}))
	return metadata, err
}

func (gc *GitlabClient) AcceptMergeRequest(projectID string, mrID int64) (*gitlab.MergeRequest, error) {
	mr, _, err := gc.client.MergeRequests.AcceptMergeRequest(projectID, mrID, nil)
	return mr, err
}

func (gc *GitlabClient) GetCommitStatusConclusion(statusName, projectID, commitSHA string, mergeRequestID int64) string {
	var matchingStatus *gitlab.CommitStatus
	timeout := time.Minute * 10

	gomega.Eventually(func() bool {
		statuses, _, err := gc.client.Commits.GetCommitStatuses(projectID, commitSHA, &gitlab.GetCommitStatusesOptions{})
		if err != nil {
			fmt.Printf("got error when listing commit statuses: %+v\n", err)
			return false
		}
		for _, status := range statuses {
			if strings.Contains(status.Name, statusName) {
				matchingStatus = status
				return true
			}
		}
		return false
	}, timeout, time.Second*2).Should(gomega.BeTrue(), fmt.Sprintf("timed out waiting for the PaC commit status to appear for %s", commitSHA))

	gomega.Eventually(func() bool {
		statuses, _, err := gc.client.Commits.GetCommitStatuses(projectID, commitSHA, &gitlab.GetCommitStatusesOptions{})
		if err != nil {
			fmt.Printf("got error when checking commit status: %+v\n", err)
			return false
		}
		for _, status := range statuses {
			if strings.Contains(status.Name, statusName) {
				currentState := status.Status
				if currentState != "pending" && currentState != "running" {
					matchingStatus = status
					return true
				}
				fmt.Printf("expecting commit status to be completed, got: %s\n", currentState)
				return false
			}
		}
		return false
	}, timeout, time.Second*2).Should(gomega.BeTrue(), fmt.Sprintf("timed out waiting for the PaC commit status to be completed for %s", commitSHA))

	return matchingStatus.Status
}

// EnsureBranchExists checks if a branch exists in the repository and creates one from
// fallback branch if not.
func (gc *GitlabClient) EnsureBranchExists(projectID, branchName, fallbackBranch string) error {
	exists, err := gc.ExistsBranch(projectID, branchName)
	if err != nil {
		return fmt.Errorf("error checking if branch '%s' exists: %w", branchName, err)
	}
	if exists {
		return nil
	}
	// Branch doesn't exist, create it from fallback branch
	return gc.CreateBranch(projectID, branchName, fallbackBranch)
}
