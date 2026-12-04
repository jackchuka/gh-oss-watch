package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

// ErrNoAlertAccess indicates the token cannot read Dependabot alerts for a repo
// (un-owned repo, or alerts disabled). Treated as "skip", not a hard error.
var ErrNoAlertAccess = errors.New("no access to dependabot alerts")

type RepoAPIData struct {
	Name            string    `json:"name"`
	Owner           OwnerData `json:"owner"`
	StargazersCount int       `json:"stargazers_count"`
	ForksCount      int       `json:"forks_count"`
	UpdatedAt       time.Time `json:"updated_at"`
	DefaultBranch   string    `json:"default_branch"`
	Language        string    `json:"language"`
}

type OwnerData struct {
	Login string `json:"login"`
}

type OpenCountsAPIData struct {
	Issues       int
	PullRequests int
}

type ReleaseAPIData struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	PublishedAt time.Time `json:"published_at"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
}

type CommitsComparisonAPIData struct {
	AheadBy      int `json:"ahead_by"`
	TotalCommits int `json:"total_commits"`
}

type UserAPIData struct {
	Login string `json:"login"`
}

type DependabotAlertAPIData struct {
	State            string `json:"state"`
	SecurityAdvisory struct {
		GHSAID string `json:"ghsa_id"`
	} `json:"security_advisory"`
	SecurityVulnerability struct {
		Severity            string `json:"severity"`
		VulnerableRange     string `json:"vulnerable_version_range"`
		FirstPatchedVersion struct {
			Identifier string `json:"identifier"`
		} `json:"first_patched_version"`
		Package struct {
			Name      string `json:"name"`
			Ecosystem string `json:"ecosystem"`
		} `json:"package"`
	} `json:"security_vulnerability"`
	Dependency struct {
		Scope string `json:"scope"`
	} `json:"dependency"`
}

type GitHubAPIClientImpl struct {
	client      *api.RESTClient
	gqlClient   *api.GraphQLClient
	retryConfig RetryConfig
}

func NewGitHubAPIClient(enableCache bool) (GitHubAPIClient, error) {
	opts := api.ClientOptions{
		EnableCache: enableCache,
		CacheTTL:    1 * time.Minute,
	}
	restClient, err := api.NewRESTClient(opts)
	if err != nil {
		return nil, NewConfigError("failed to create GitHub API client", err)
	}
	gqlClient, err := api.NewGraphQLClient(opts)
	if err != nil {
		return nil, NewConfigError("failed to create GitHub GraphQL client", err)
	}

	return &GitHubAPIClientImpl{
		client:      restClient,
		gqlClient:   gqlClient,
		retryConfig: DefaultRetryConfig(),
	}, nil
}

func (c *GitHubAPIClientImpl) Get(ctx context.Context, path string, response any) error {
	return WithRetry(ctx, c.retryConfig, func() error {
		resp, err := c.client.RequestWithContext(ctx, "GET", path, nil)
		if err != nil {
			return err
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		decoder := json.NewDecoder(resp.Body)
		if err := decoder.Decode(response); err != nil {
			return NewAPIError("failed to decode JSON response", resp.StatusCode, "", err)
		}

		return nil
	})
}

func (c *GitHubAPIClientImpl) GetRepoData(ctx context.Context, owner, repo string) (*RepoAPIData, error) {
	repoPath := fmt.Sprintf("repos/%s/%s", owner, repo)
	var repoData RepoAPIData

	err := c.Get(ctx, repoPath, &repoData)
	if err != nil {
		var httpErr *api.HTTPError
		if errors.As(err, &httpErr) {
			return nil, NewAPIError("failed to fetch repository data", httpErr.StatusCode, fmt.Sprintf("%s/%s", owner, repo), err)
		}
		return nil, err
	}

	return &repoData, nil
}

// REST's open_issues_count includes pull requests, and /pulls is paginated,
// so GraphQL totalCount is the only single-call way to get both exactly.
const openCountsQuery = `query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    issues(states: OPEN) { totalCount }
    pullRequests(states: OPEN) { totalCount }
  }
}`

func (c *GitHubAPIClientImpl) GetOpenCounts(ctx context.Context, owner, repo string) (*OpenCountsAPIData, error) {
	var resp struct {
		Repository struct {
			Issues       struct{ TotalCount int }
			PullRequests struct{ TotalCount int }
		}
	}
	vars := map[string]any{"owner": owner, "name": repo}

	err := WithRetry(ctx, c.retryConfig, func() error {
		return c.gqlClient.DoWithContext(ctx, openCountsQuery, vars, &resp)
	})
	if err != nil {
		var httpErr *api.HTTPError
		if errors.As(err, &httpErr) {
			return nil, NewAPIError("failed to fetch open issue and pull request counts", httpErr.StatusCode, fmt.Sprintf("%s/%s", owner, repo), err)
		}
		return nil, err
	}

	return &OpenCountsAPIData{
		Issues:       resp.Repository.Issues.TotalCount,
		PullRequests: resp.Repository.PullRequests.TotalCount,
	}, nil
}

func (c *GitHubAPIClientImpl) GetLatestRelease(ctx context.Context, owner, repo string) (*ReleaseAPIData, error) {
	releasePath := fmt.Sprintf("repos/%s/%s/releases/latest", owner, repo)
	var release ReleaseAPIData

	err := c.Get(ctx, releasePath, &release)
	if err != nil {
		var httpErr *api.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == 404 {
			return nil, nil // no releases exist
		}
		var ghErr *GitHubError
		if errors.As(err, &ghErr) && ghErr.Type == ErrorTypeNotFound {
			return nil, nil // no releases exist
		}
		return nil, err
	}

	return &release, nil
}

func (c *GitHubAPIClientImpl) CompareCommits(ctx context.Context, owner, repo, base, head string) (*CommitsComparisonAPIData, error) {
	comparePath := fmt.Sprintf("repos/%s/%s/compare/%s...%s", owner, repo, base, head)
	var comparison CommitsComparisonAPIData

	err := c.Get(ctx, comparePath, &comparison)
	if err != nil {
		var httpErr *api.HTTPError
		if errors.As(err, &httpErr) {
			return nil, NewAPIError("failed to compare commits", httpErr.StatusCode, fmt.Sprintf("%s/%s", owner, repo), err)
		}
		return nil, err
	}

	return &comparison, nil
}

func (c *GitHubAPIClientImpl) getPaginated(ctx context.Context, path string) ([]UserAPIData, error) {
	var all []UserAPIData
	currentPath := path

	for currentPath != "" {
		var page []UserAPIData
		nextPath, err := c.getPage(ctx, currentPath, &page)
		if err != nil {
			return all, err
		}
		all = append(all, page...)
		currentPath = nextPath
	}

	return all, nil
}

func (c *GitHubAPIClientImpl) getPage(ctx context.Context, path string, result *[]UserAPIData) (string, error) {
	var nextPath string

	err := WithRetry(ctx, c.retryConfig, func() error {
		resp, err := c.client.RequestWithContext(ctx, "GET", path, nil)
		if err != nil {
			return err
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		decoder := json.NewDecoder(resp.Body)
		if err := decoder.Decode(result); err != nil {
			return NewAPIError("failed to decode JSON response", resp.StatusCode, "", err)
		}

		nextPath = parseNextLink(resp.Header.Get("Link"))
		return nil
	})

	return nextPath, err
}

func parseNextLink(linkHeader string) string {
	if linkHeader == "" {
		return ""
	}
	for _, part := range strings.Split(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if strings.Contains(part, `rel="next"`) {
			start := strings.Index(part, "<")
			end := strings.Index(part, ">")
			if start >= 0 && end > start {
				link := part[start+1 : end]
				if idx := strings.Index(link, "/repos/"); idx >= 0 {
					return link[idx+1:]
				}
			}
		}
	}
	return ""
}

func (c *GitHubAPIClientImpl) GetStargazers(ctx context.Context, owner, repo string) ([]UserAPIData, error) {
	path := fmt.Sprintf("repos/%s/%s/stargazers?per_page=100", owner, repo)

	users, err := c.getPaginated(ctx, path)
	if err != nil {
		var httpErr *api.HTTPError
		if errors.As(err, &httpErr) {
			return nil, NewAPIError("failed to fetch stargazers", httpErr.StatusCode, fmt.Sprintf("%s/%s", owner, repo), err)
		}
		return nil, err
	}

	return users, nil
}

func (c *GitHubAPIClientImpl) GetDependabotAlerts(ctx context.Context, owner, repo string) ([]DependabotAlertAPIData, error) {
	path := fmt.Sprintf("repos/%s/%s/dependabot/alerts?state=open&per_page=100", owner, repo)
	var all []DependabotAlertAPIData

	for path != "" {
		var page []DependabotAlertAPIData
		next, err := c.getAlertsPage(ctx, path, &page)
		if err != nil {
			var httpErr *api.HTTPError
			if errors.As(err, &httpErr) {
				// A secondary rate-limit also surfaces as 403; that's transient, so
				// propagate it rather than misreporting the repo as inaccessible.
				if isSecondaryRateLimit(httpErr) {
					return nil, err
				}
				if httpErr.StatusCode == 403 || httpErr.StatusCode == 404 {
					return nil, ErrNoAlertAccess
				}
			}
			var ghErr *GitHubError
			if errors.As(err, &ghErr) && (ghErr.Type == ErrorTypeAuth || ghErr.Type == ErrorTypeNotFound) {
				return nil, ErrNoAlertAccess
			}
			return nil, err
		}
		all = append(all, page...)
		path = next
	}

	return all, nil
}

// isSecondaryRateLimit reports whether a 403 is a (transient) secondary rate
// limit rather than a permanent access denial. GitHub signals this with a
// Retry-After header and/or a "rate limit" message.
func isSecondaryRateLimit(httpErr *api.HTTPError) bool {
	if httpErr.StatusCode != 403 {
		return false
	}
	if httpErr.Headers.Get("Retry-After") != "" {
		return true
	}
	return strings.Contains(strings.ToLower(httpErr.Message), "rate limit")
}

func (c *GitHubAPIClientImpl) getAlertsPage(ctx context.Context, path string, result *[]DependabotAlertAPIData) (string, error) {
	var nextPath string

	err := WithRetry(ctx, c.retryConfig, func() error {
		resp, err := c.client.RequestWithContext(ctx, "GET", path, nil)
		if err != nil {
			return err
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		decoder := json.NewDecoder(resp.Body)
		if err := decoder.Decode(result); err != nil {
			return NewAPIError("failed to decode JSON response", resp.StatusCode, "", err)
		}

		nextPath = parseNextLink(resp.Header.Get("Link"))
		return nil
	})

	return nextPath, err
}
