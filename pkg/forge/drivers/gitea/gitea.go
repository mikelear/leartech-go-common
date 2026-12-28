// Package gitea is the Gitea/Forgejo driver for forge.Forge. Forgejo is API-
// compatible with Gitea, so one driver serves both.
package gitea

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/mikelear/leartech-go-common/pkg/forge"
)

// Client implements forge.Forge against the Gitea/Forgejo REST API (/api/v1).
type Client struct {
	base  string // instance base, e.g. https://forgejo.example.com
	token string
	http  *http.Client
}

// New returns a Gitea/Forgejo Forge presenting token at base, where base is the
// instance root (NOT including /api/v1 — the driver adds it). A nil http.Client
// uses http.DefaultClient.
func New(base, token string, h *http.Client) *Client {
	if h == nil {
		h = http.DefaultClient
	}
	return &Client{base: strings.TrimSuffix(base, "/"), token: token, http: h}
}

// Kind reports which forge REST shape this client speaks.
func (c *Client) Kind() forge.Kind { return forge.KindGitea }

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("gitea: marshal body: %w", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/v1"+path, rdr)
	if err != nil {
		return fmt.Errorf("gitea: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		// Gitea/Forgejo use "token <token>" (not Bearer) for a personal token.
		req.Header.Set("Authorization", "token "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("gitea: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if err := statusError(resp.StatusCode, raw); err != nil {
		return err
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("gitea: decode %s %s: %w", method, path, err)
		}
	}
	return nil
}

func statusError(code int, body []byte) error {
	if code >= 200 && code < 300 {
		return nil
	}
	msg := strings.TrimSpace(string(body))
	switch code {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", forge.ErrUnauthorized, msg)
	case http.StatusForbidden:
		return fmt.Errorf("%w: %s", forge.ErrForbidden, msg)
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", forge.ErrNotFound, msg)
	case http.StatusConflict, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %s", forge.ErrConflict, msg)
	case http.StatusTooManyRequests:
		return fmt.Errorf("%w: %s", forge.ErrRateLimited, msg)
	}
	if code >= 500 {
		return fmt.Errorf("%w: %d %s", forge.ErrUnavailable, code, msg)
	}
	return fmt.Errorf("gitea: unexpected status %d: %s", code, msg)
}

type gtComment struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	HTMLURL   string `json:"html_url"`
	CreatedAt string `json:"created_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
}

func (g gtComment) toForge() forge.Comment {
	return forge.Comment{ID: g.ID, Body: g.Body, HTMLURL: g.HTMLURL, AuthorLogin: g.User.Login, CreatedAt: g.CreatedAt}
}

// ListIssueComments implements forge.Forge.
func (c *Client) ListIssueComments(ctx context.Context, repo forge.Repo, number int) ([]forge.Comment, error) {
	var out []forge.Comment
	page := 1
	for {
		var batch []gtComment
		path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?limit=50&page=%d",
			repo.Owner, repo.Name, number, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		for _, b := range batch {
			out = append(out, b.toForge())
		}
		if len(batch) < 50 {
			return out, nil
		}
		page++
	}
}

// CreateIssueComment implements forge.Forge.
func (c *Client) CreateIssueComment(ctx context.Context, repo forge.Repo, number int, body string) (forge.Comment, error) {
	var out gtComment
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", repo.Owner, repo.Name, number)
	if err := c.do(ctx, http.MethodPost, path, map[string]string{"body": body}, &out); err != nil {
		return forge.Comment{}, err
	}
	return out.toForge(), nil
}

// UpdateIssueComment implements forge.Forge.
func (c *Client) UpdateIssueComment(ctx context.Context, repo forge.Repo, commentID int64, body string) (forge.Comment, error) {
	var out gtComment
	path := fmt.Sprintf("/repos/%s/%s/issues/comments/%s", repo.Owner, repo.Name, strconv.FormatInt(commentID, 10))
	if err := c.do(ctx, http.MethodPatch, path, map[string]string{"body": body}, &out); err != nil {
		return forge.Comment{}, err
	}
	return out.toForge(), nil
}

type gtPull struct {
	Number         int    `json:"number"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	MergedAt       string `json:"merged_at"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	Mergeable      bool   `json:"mergeable"`
	HTMLURL        string `json:"html_url"`
	Head           struct {
		Ref   string `json:"ref"`
		Label string `json:"label"`
		SHA   string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func (p gtPull) toForge() forge.PullRequest {
	labels := make([]string, 0, len(p.Labels))
	for _, l := range p.Labels {
		if l.Name != "" {
			labels = append(labels, l.Name)
		}
	}
	// Gitea reports mergeable as a bool, not GitHub's word. Map it onto the
	// shared Mergeable string so a caller reads one field across forges:
	// "clean" when mergeable, "dirty" when not.
	mergeable := ""
	if p.State == "open" {
		if p.Mergeable {
			mergeable = "clean"
		} else {
			mergeable = "dirty"
		}
	}
	return forge.PullRequest{
		Number: p.Number, Title: p.Title, Body: p.Body,
		HeadBranch: headBranch(p.Head.Ref, p.Head.Label), BaseBranch: p.Base.Ref,
		HeadSHA: p.Head.SHA, BaseSHA: p.Base.SHA,
		State: p.State, Merged: p.Merged, MergedAt: p.MergedAt,
		MergeCommitSHA: p.MergeCommitSHA, Mergeable: mergeable,
		Labels: labels, HTMLURL: p.HTMLURL,
	}
}

// headBranch resolves the PR's head branch NAME from a Gitea/Forgejo head object.
//
// Forgejo reports head.ref as the synthetic "refs/pull/<n>/head" with the branch in
// head.label (measured on customer17: {"ref":"refs/pull/2/head",
// "label":"docs/how-it-is-verified"}), where GitHub reports the branch name in head.ref.
// A refs/pull/ ref is therefore resolved from the label, with any "owner:" prefix stripped.
//
// proven-by: TestPullRequestHeadBranch_ResolvedFromForgejoPullRef
// proven-by: TestPullRequestHeadBranch_PlainRefAndOwnerLabel
// proven-by: TestFindOpenPRByHead_MatchesForgejoPullRef
func headBranch(ref, label string) string {
	if !strings.HasPrefix(ref, "refs/pull/") {
		return ref
	}
	if i := strings.LastIndex(label, ":"); i >= 0 {
		return label[i+1:]
	}
	return label
}

// GetPullRequest implements forge.Forge.
func (c *Client) GetPullRequest(ctx context.Context, repo forge.Repo, number int) (forge.PullRequest, error) {
	var out gtPull
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", repo.Owner, repo.Name, number)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return forge.PullRequest{}, err
	}
	return out.toForge(), nil
}

// FindOpenPRByHead implements forge.Forge.
func (c *Client) FindOpenPRByHead(ctx context.Context, repo forge.Repo, head string) (forge.PullRequest, error) {
	// Gitea's /pulls has no head filter; list open and match client-side.
	var out []gtPull
	path := fmt.Sprintf("/repos/%s/%s/pulls?state=open&limit=50", repo.Owner, repo.Name)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return forge.PullRequest{}, err
	}
	for _, p := range out {
		if headBranch(p.Head.Ref, p.Head.Label) == head {
			return p.toForge(), nil
		}
	}
	return forge.PullRequest{}, fmt.Errorf("%w: no open PR for head %q", forge.ErrNotFound, head)
}

// EnsurePR implements forge.Forge (adopt-or-create).
func (c *Client) EnsurePR(ctx context.Context, opt forge.OpenPROptions) (forge.PullRequest, error) {
	if pr, err := c.FindOpenPRByHead(ctx, opt.Repo, opt.Head); err == nil {
		return pr, nil // adopt
	}
	var out gtPull
	path := fmt.Sprintf("/repos/%s/%s/pulls", opt.Repo.Owner, opt.Repo.Name)
	body := map[string]string{"title": opt.Title, "head": opt.Head, "base": opt.Base, "body": opt.Body}
	if err := c.do(ctx, http.MethodPost, path, body, &out); err != nil {
		return forge.PullRequest{}, err
	}
	return out.toForge(), nil
}

var _ forge.Forge = (*Client)(nil)

type gtFile struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// ListOpenPRs implements forge.Forge: every open PR, following pagination.
func (c *Client) ListOpenPRs(ctx context.Context, repo forge.Repo) ([]forge.PullRequest, error) {
	var out []forge.PullRequest
	page := 1
	for {
		var batch []gtPull
		path := fmt.Sprintf("/repos/%s/%s/pulls?state=open&limit=50&page=%d",
			repo.Owner, repo.Name, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		for _, b := range batch {
			out = append(out, b.toForge())
		}
		if len(batch) < 50 {
			return out, nil
		}
		page++
	}
}

// gtStatus is the wire shape of one Gitea commit status (same fields as
// GitHub's; Gitea's API is compatible here).
type gtStatus struct {
	Context     string `json:"context"`
	State       string `json:"status"`
	TargetURL   string `json:"target_url"`
	Description string `json:"description"`
	UpdatedAt   string `json:"updated_at"`
}

// CommitStatuses implements forge.Forge: the statuses on one SHA.
func (c *Client) CommitStatuses(ctx context.Context, repo forge.Repo, sha string) ([]forge.CommitStatus, error) {
	var batch []gtStatus
	path := fmt.Sprintf("/repos/%s/%s/statuses/%s?limit=100", repo.Owner, repo.Name, sha)
	if err := c.do(ctx, http.MethodGet, path, nil, &batch); err != nil {
		return nil, err
	}
	out := make([]forge.CommitStatus, 0, len(batch))
	for _, st := range batch {
		out = append(out, forge.CommitStatus{
			Context: st.Context, State: st.State, TargetURL: st.TargetURL,
			Description: st.Description, UpdatedAt: st.UpdatedAt,
		})
	}
	return out, nil
}

// ChangedFiles implements forge.Forge.
func (c *Client) ChangedFiles(ctx context.Context, repo forge.Repo, number int) ([]forge.ChangedFile, error) {
	var out []forge.ChangedFile
	page := 1
	for {
		var batch []gtFile
		path := fmt.Sprintf("/repos/%s/%s/pulls/%d/files?limit=50&page=%d",
			repo.Owner, repo.Name, number, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		for _, f := range batch {
			out = append(out, forge.ChangedFile{Path: f.Filename, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions})
		}
		if len(batch) < 50 {
			return out, nil
		}
		page++
	}
}

// PullRequestDiff implements forge.Forge. Gitea/Forgejo serve the raw diff at
// /pulls/{n}.diff (no special Accept header needed).
func (c *Client) PullRequestDiff(ctx context.Context, repo forge.Repo, number int) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d.diff", c.base, repo.Owner, repo.Name, number), nil)
	if err != nil {
		return "", fmt.Errorf("gitea: build diff request: %w", err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "token "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("gitea: get diff: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if err := statusError(resp.StatusCode, raw); err != nil {
		return "", err
	}
	return string(raw), nil
}

// FindPRByHead implements forge.Forge. Gitea has no head/state filter on /pulls,
// so it lists the requested state and matches head client-side.
func (c *Client) FindPRByHead(ctx context.Context, repo forge.Repo, head string, state forge.PRState) (forge.PullRequest, error) {
	var out []gtPull
	path := fmt.Sprintf("/repos/%s/%s/pulls?state=%s&limit=50", repo.Owner, repo.Name, state)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return forge.PullRequest{}, err
	}
	for _, p := range out {
		if headBranch(p.Head.Ref, p.Head.Label) == head {
			return p.toForge(), nil
		}
	}
	return forge.PullRequest{}, fmt.Errorf("%w: no %s PR for head %q", forge.ErrNotFound, state, head)
}

type gtIssue struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	State   string `json:"state"`
	HTMLURL string `json:"html_url"`
	Labels  []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// gtSearchIssue is one row of Gitea's cross-repository issues search. `pull_request` is absent
// (null) on an issue and an object on a pull request.
type gtSearchIssue struct {
	Number     int    `json:"number"`
	Title      string `json:"title"`
	State      string `json:"state"`
	HTMLURL    string `json:"html_url"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest json.RawMessage `json:"pull_request"`
}

// GetIssue implements forge.Forge.
func (c *Client) GetIssue(ctx context.Context, repo forge.Repo, number int) (forge.Issue, error) {
	var out gtIssue
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", repo.Owner, repo.Name, number)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return forge.Issue{}, err
	}
	return out.toForge(), nil
}

// toForge maps Gitea's issue wire shape onto the forge-neutral one.
func (g gtIssue) toForge() forge.Issue {
	labels := make([]string, 0, len(g.Labels))
	for _, l := range g.Labels {
		if l.Name != "" {
			labels = append(labels, l.Name)
		}
	}
	return forge.Issue{
		Number: g.Number, Title: g.Title, Body: g.Body,
		State: g.State, Labels: labels, URL: g.HTMLURL,
	}
}

// SearchIssues implements forge.Forge: Gitea's cross-repository issues search, which is the
// equivalent of `gh search issues`. `labels` is an OR list there (an item needs any one of them).
func (c *Client) SearchIssues(ctx context.Context, labels []string, state string) ([]forge.Issue, error) {
	if state == "" {
		state = "open"
	}
	q := url.Values{}
	q.Set("state", state)
	q.Set("limit", "50")
	if len(labels) > 0 {
		q.Set("labels", strings.Join(labels, ","))
	}
	var out []forge.Issue
	for page := 1; ; page++ {
		q.Set("page", strconv.Itoa(page))
		var batch []gtSearchIssue
		if err := c.do(ctx, http.MethodGet, "/repos/issues/search?"+q.Encode(), nil, &batch); err != nil {
			return nil, err
		}
		for _, it := range batch {
			names := make([]string, 0, len(it.Labels))
			for _, l := range it.Labels {
				if l.Name != "" {
					names = append(names, l.Name)
				}
			}
			out = append(out, forge.Issue{
				Number: it.Number, Title: it.Title, State: it.State, Labels: names,
				URL: it.HTMLURL, Repo: it.Repository.FullName, IsPR: jsonPresent(it.PullRequest),
			})
		}
		if len(batch) < 50 {
			return out, nil
		}
	}
}

// CreateIssue implements forge.Forge.
//
// Gitea/Forgejo take label IDs in CreateIssueOption; a name sent as a string is a 409
// from the forge. Each name is resolved to its id on THIS repository first, and a name
// the repository does not define is an error naming it.
func (c *Client) CreateIssue(ctx context.Context, repo forge.Repo, title, body string, labels []string) (forge.Issue, error) {
	var out gtIssue
	path := fmt.Sprintf("/repos/%s/%s/issues", repo.Owner, repo.Name)
	in := map[string]any{"title": title, "body": body}
	if len(labels) > 0 {
		ids, err := c.labelIDs(ctx, repo, labels)
		if err != nil {
			return forge.Issue{}, err
		}
		in["labels"] = ids
	}
	if err := c.do(ctx, http.MethodPost, path, in, &out); err != nil {
		return forge.Issue{}, err
	}
	return out.toForge(), nil
}

// labelIDs resolves label names to the ids this repository defines them under, paging
// through the label list.
func (c *Client) labelIDs(ctx context.Context, repo forge.Repo, names []string) ([]int64, error) {
	byName, err := c.labelIndex(ctx, repo)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(names))
	for _, n := range names {
		id, ok := byName[n]
		if !ok {
			return nil, fmt.Errorf("gitea: label %q is not defined on %s/%s", n, repo.Owner, repo.Name)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// labelIndex is the repo's labels by name, paging through the label list.
func (c *Client) labelIndex(ctx context.Context, repo forge.Repo) (map[string]int64, error) {
	type gtLabel struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	byName := map[string]int64{}
	for page := 1; ; page++ {
		var batch []gtLabel
		u := fmt.Sprintf("/repos/%s/%s/labels?limit=50&page=%d", repo.Owner, repo.Name, page)
		if err := c.do(ctx, http.MethodGet, u, nil, &batch); err != nil {
			return nil, err
		}
		for _, l := range batch {
			byName[l.Name] = l.ID
		}
		if len(batch) < 50 {
			return byName, nil
		}
	}
}

// UpdateIssue implements forge.Forge.
func (c *Client) UpdateIssue(ctx context.Context, repo forge.Repo, number int, body string) (forge.Issue, error) {
	var out gtIssue
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", repo.Owner, repo.Name, number)
	if err := c.do(ctx, http.MethodPatch, path, map[string]any{"body": body}, &out); err != nil {
		return forge.Issue{}, err
	}
	return out.toForge(), nil
}

// CloseIssue implements forge.Forge.
func (c *Client) CloseIssue(ctx context.Context, repo forge.Repo, number int) (forge.Issue, error) {
	var out gtIssue
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", repo.Owner, repo.Name, number)
	if err := c.do(ctx, http.MethodPatch, path, map[string]any{"state": "closed"}, &out); err != nil {
		return forge.Issue{}, err
	}
	return out.toForge(), nil
}

// AddIssueLabels implements forge.Forge: the add-labels endpoint takes ids, so each name is
// ensured on the repo and resolved to its id first.
func (c *Client) AddIssueLabels(ctx context.Context, repo forge.Repo, number int, labels []string) (forge.Issue, error) {
	if len(labels) == 0 {
		return c.GetIssue(ctx, repo, number)
	}
	for _, n := range labels {
		if err := c.EnsureLabel(ctx, repo, n, defaultLabelColor, ""); err != nil {
			return forge.Issue{}, err
		}
	}
	ids, err := c.labelIDs(ctx, repo, labels)
	if err != nil {
		return forge.Issue{}, err
	}
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/labels", repo.Owner, repo.Name, number)
	if err := c.do(ctx, http.MethodPost, path, map[string]any{"labels": ids}, nil); err != nil {
		return forge.Issue{}, err
	}
	return c.GetIssue(ctx, repo, number)
}

// defaultLabelColor is the colour a label created here is given when the caller names none.
const defaultLabelColor = "ededed"

// EnsureLabel implements forge.Forge. Gitea addresses a label by id, so the repo's label list
// is the only way to ask whether the name is already defined.
func (c *Client) EnsureLabel(ctx context.Context, repo forge.Repo, name, color, description string) error {
	byName, err := c.labelIndex(ctx, repo)
	if err != nil {
		return err
	}
	if _, ok := byName[name]; ok {
		return nil
	}
	in := map[string]any{"name": name, "color": strings.TrimPrefix(color, "#")}
	if description != "" {
		in["description"] = description
	}
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/labels", repo.Owner, repo.Name), in, nil)
}

// FileAt implements forge.Forge. Gitea/Forgejo return the contents base64-encoded
// on the same contents endpoint, so the shape matches the GitHub driver's.
func (c *Client) FileAt(ctx context.Context, repo forge.Repo, path, ref string) (forge.File, error) {
	var out struct {
		Path     string `json:"path"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	u := fmt.Sprintf("/repos/%s/%s/contents/%s", repo.Owner, repo.Name, strings.TrimPrefix(path, "/"))
	if ref != "" {
		u += "?ref=" + ref
	}
	if err := c.do(ctx, http.MethodGet, u, nil, &out); err != nil {
		return forge.File{}, err
	}
	raw := strings.ReplaceAll(out.Content, "\n", "")
	dec, derr := base64.StdEncoding.DecodeString(raw)
	if derr != nil {
		return forge.File{}, fmt.Errorf("gitea: decode contents of %s: %w", path, derr)
	}
	p := out.Path
	if p == "" {
		p = path
	}
	return forge.File{Path: p, Content: string(dec)}, nil
}

// HeadSHA implements forge.Forge.
func (c *Client) HeadSHA(ctx context.Context, repo forge.Repo, ref string) (string, error) {
	if ref == "" {
		ref = "HEAD"
	}
	// /commits?sha= returns a LIST of commits (newest first), so the reply
	// decodes as an array — found live against Forgejo: the struct decode
	// failed on every call and no unit test caught it because the fakes
	// mirrored the same wrong shape.
	var out []struct {
		SHA string `json:"sha"`
	}
	path := fmt.Sprintf("/repos/%s/%s/commits?limit=1&sha=%s", repo.Owner, repo.Name, ref)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return "", err
	}
	if len(out) == 0 || out[0].SHA == "" {
		return "", fmt.Errorf("%w: no commit at ref %q in %s", forge.ErrNotFound, ref, repo)
	}
	return out[0].SHA, nil
}

// CompareRefs implements forge.Forge.
func (c *Client) CompareRefs(ctx context.Context, repo forge.Repo, base, head string) (forge.Compare, error) {
	var out struct {
		TotalCommits int `json:"total_commits"`
		Commits      []struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message string `json:"message"`
			} `json:"commit"`
		} `json:"commits"`
		Files []gtFile `json:"files"`
	}
	path := fmt.Sprintf("/repos/%s/%s/compare/%s...%s", repo.Owner, repo.Name, base, head)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return forge.Compare{}, err
	}
	cmp := forge.Compare{AheadBy: out.TotalCommits}
	for _, cm := range out.Commits {
		cmp.Commits = append(cmp.Commits, forge.Commit{SHA: cm.SHA, Message: cm.Commit.Message})
	}
	for _, f := range out.Files {
		cmp.Files = append(cmp.Files, forge.ChangedFile{
			Path: f.Filename, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions,
		})
	}
	return cmp, nil
}

// ── AdminForge surface ─────────────────────────────────────────────

// AuthenticatedUser implements AdminForge.
func (c *Client) AuthenticatedUser(ctx context.Context) (string, error) {
	var out struct {
		Login string `json:"login"`
	}
	if err := c.do(ctx, http.MethodGet, "/user", nil, &out); err != nil {
		return "", err
	}
	return out.Login, nil
}

// CreateUserRepo implements AdminForge.
func (c *Client) CreateUserRepo(ctx context.Context, name, description string, private, autoInit bool) (forge.Repo, error) {
	var out struct {
		FullName string `json:"full_name"`
	}
	body := map[string]any{"name": name, "description": description, "private": private, "auto_init": autoInit}
	if err := c.do(ctx, http.MethodPost, "/user/repos", body, &out); err != nil {
		return forge.Repo{}, err
	}
	owner, n, ok := strings.Cut(out.FullName, "/")
	if !ok {
		return forge.Repo{}, fmt.Errorf("gitea: create repo: unexpected full_name %q", out.FullName)
	}
	return forge.Repo{Owner: owner, Name: n}, nil
}

// CreateOrgRepo implements AdminForge.
func (c *Client) CreateOrgRepo(ctx context.Context, org, name, description string, private, autoInit bool) (forge.Repo, error) {
	var out struct {
		FullName string `json:"full_name"`
	}
	body := map[string]any{"name": name, "description": description, "private": private, "auto_init": autoInit}
	path := fmt.Sprintf("/orgs/%s/repos", org)
	if err := c.do(ctx, http.MethodPost, path, body, &out); err != nil {
		return forge.Repo{}, err
	}
	owner, n, ok := strings.Cut(out.FullName, "/")
	if !ok {
		return forge.Repo{}, fmt.Errorf("gitea: create org repo: unexpected full_name %q", out.FullName)
	}
	return forge.Repo{Owner: owner, Name: n}, nil
}

// AddCollaborator implements AdminForge. Gitea takes read|write|admin; the
// GitHub vocabulary maps onto it.
func (c *Client) AddCollaborator(ctx context.Context, repo forge.Repo, username, permission string) error {
	switch permission {
	case "pull", "triage", "read":
		permission = "read"
	case "maintain", "push", "write":
		permission = "write"
	case "admin":
	default:
		permission = "write"
	}
	path := fmt.Sprintf("/repos/%s/%s/collaborators/%s", repo.Owner, repo.Name, username)
	body := map[string]any{"permission": permission}
	return c.do(ctx, http.MethodPut, path, body, nil)
}

// jsonPresent: a JSON null unmarshals into json.RawMessage as the bytes "null", which is non-nil.
func jsonPresent(v json.RawMessage) bool {
	t := strings.TrimSpace(string(v))
	return t != "" && t != "null"
}
