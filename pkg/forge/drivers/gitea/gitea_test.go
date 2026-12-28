package gitea_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mikelear/leartech-go-common/pkg/forge"
	"github.com/mikelear/leartech-go-common/pkg/forge/drivers/gitea"
)

func TestKind(t *testing.T) {
	if gitea.New("https://f", "", nil).Kind() != forge.KindGitea {
		t.Fatal("kind")
	}
}

func TestUsesApiV1PathAndTokenHeader(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{"number":1,"head":{"ref":"x"},"base":{"ref":"main"}}`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "tok", srv.Client())
	if _, err := c.GetPullRequest(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 1); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotPath, "/api/v1/") {
		t.Fatalf("gitea path must be under /api/v1, got %q", gotPath)
	}
	if gotAuth != "token tok" {
		t.Fatalf("gitea auth header = %q, want 'token tok' (not Bearer)", gotAuth)
	}
}

func TestFindOpenPRByHead_MatchesClientSide(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Gitea has no head filter — returns all open; driver matches locally.
		w.Write([]byte(`[{"number":3,"state":"open","head":{"ref":"other"},"base":{"ref":"main"}},
		                 {"number":8,"state":"open","head":{"ref":"feat"},"base":{"ref":"main"}}]`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	pr, err := c.FindOpenPRByHead(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "feat")
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 8 {
		t.Fatalf("matched wrong PR: %d", pr.Number)
	}
}

func TestFindOpenPRByHead_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	_, err := c.FindOpenPRByHead(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "feat")
	if !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestStatusMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte(`{"message":"forgejo says no"}`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	_, err := c.GetPullRequest(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 1)
	if !errors.Is(err, forge.ErrForbidden) || !strings.Contains(err.Error(), "forgejo says no") {
		t.Fatalf("want wrapped ErrForbidden with forge message, got %v", err)
	}
}

func TestCommentCRUD(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Write([]byte(`[{"id":11,"body":"hi","user":{"login":"bot"}}]`))
		case http.MethodPost:
			w.Write([]byte(`{"id":12,"body":"new"}`))
		case http.MethodPatch:
			w.Write([]byte(`{"id":11,"body":"edited"}`))
		}
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	repo := forge.Repo{Owner: "o", Name: "r"}

	list, err := c.ListIssueComments(context.Background(), repo, 1)
	if err != nil || len(list) != 1 || list[0].AuthorLogin != "bot" {
		t.Fatalf("list: %+v %v", list, err)
	}
	cr, err := c.CreateIssueComment(context.Background(), repo, 1, "new")
	if err != nil || cr.ID != 12 {
		t.Fatalf("create: %+v %v", cr, err)
	}
	up, err := c.UpdateIssueComment(context.Background(), repo, 11, "edited")
	if err != nil || up.Body != "edited" {
		t.Fatalf("update: %+v %v", up, err)
	}
}

func TestEnsurePR_AdoptAndCreate(t *testing.T) {
	// adopt
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Write([]byte(`[{"number":5,"state":"open","head":{"ref":"feat"}}]`))
			return
		}
		t.Error("gitea EnsurePR POSTed despite open PR")
		w.Write([]byte(`{"number":99}`))
	}))
	c := gitea.New(srv.URL, "t", srv.Client())
	pr, err := c.EnsurePR(context.Background(), forge.OpenPROptions{Repo: forge.Repo{Owner: "o", Name: "r"}, Head: "feat", Base: "main"})
	if err != nil || pr.Number != 5 {
		t.Fatalf("adopt: %+v %v", pr, err)
	}
	srv.Close()

	// create
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(201)
		w.Write([]byte(`{"number":6,"head":{"ref":"feat"}}`))
	}))
	defer srv2.Close()
	c2 := gitea.New(srv2.URL, "t", srv2.Client())
	pr2, err := c2.EnsurePR(context.Background(), forge.OpenPROptions{Repo: forge.Repo{Owner: "o", Name: "r"}, Head: "feat", Base: "main"})
	if err != nil || pr2.Number != 6 {
		t.Fatalf("create: %+v %v", pr2, err)
	}
}

func TestListComments_Paginates(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("page") == "1" {
			items := "{" + `"id":1,"body":"x"` + "}"
			out := "["
			for i := 0; i < 50; i++ {
				if i > 0 {
					out += ","
				}
				out += items
			}
			out += "]"
			w.Write([]byte(out))
			return
		}
		w.Write([]byte(`[{"id":2,"body":"last"}]`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	out, err := c.ListIssueComments(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 1)
	if err != nil || calls != 2 || len(out) != 51 {
		t.Fatalf("paginate: calls=%d n=%d err=%v", calls, len(out), err)
	}
}

func TestChangedFilesAndDiff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".diff") {
			w.Write([]byte("diff --git a/x b/x\n"))
			return
		}
		w.Write([]byte(`[{"filename":"f","status":"modified","additions":2,"deletions":1}]`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	files, err := c.ChangedFiles(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 1)
	if err != nil || len(files) != 1 || files[0].Path != "f" {
		t.Fatalf("files: %+v %v", files, err)
	}
	d, err := c.PullRequestDiff(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 1)
	if err != nil || !strings.Contains(d, "diff --git") {
		t.Fatalf("diff: %q %v", d, err)
	}
}

func TestFindPRByHead_AllMatchesMerged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") != "all" {
			t.Errorf("state = %q, want all", r.URL.Query().Get("state"))
		}
		w.Write([]byte(`[{"number":4,"state":"closed","merged":true,"head":{"ref":"feat"}}]`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	pr, err := c.FindPRByHead(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "feat", forge.StateAll)
	if err != nil || !pr.Merged || pr.Number != 4 {
		t.Fatalf("find all: %+v %v", pr, err)
	}
}

func TestGetPullRequest_MapsMergeableBoolAndLabels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{
			"number": 5, "state": "open", "mergeable": true,
			"head": {"ref": "feat", "sha": "h"}, "base": {"ref": "main", "sha": "b"},
			"labels": [{"name": "size/S"}]
		}`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	pr, err := c.GetPullRequest(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Mergeable != "clean" {
		t.Errorf("gitea mergeable bool should map to 'clean', got %q", pr.Mergeable)
	}
	if pr.HeadSHA != "h" || len(pr.Labels) != 1 || pr.Labels[0] != "size/S" {
		t.Errorf("rich fields: %+v", pr)
	}
}

func TestGetIssueAndFileAt(t *testing.T) {
	body := "hello\n"
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/contents/") {
			w.Write([]byte(`{"path":"a.txt","encoding":"base64","content":"` + enc + `"}`))
			return
		}
		w.Write([]byte(`{"number":4,"title":"t","body":"b","state":"open","labels":[{"name":"x"}]}`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	is, err := c.GetIssue(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 4)
	if err != nil || is.Title != "t" || len(is.Labels) != 1 {
		t.Fatalf("issue: %+v %v", is, err)
	}
	f, err := c.FileAt(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "a.txt", "")
	if err != nil || f.Content != body {
		t.Fatalf("file: %+v %v", f, err)
	}
}

func TestHeadSHAAndCompareRefs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/compare/") {
			w.Write([]byte(`{"total_commits":1,"commits":[{"sha":"c1","commit":{"message":"m"}}],
				"files":[{"filename":"a","status":"added","additions":1,"deletions":0}]}`))
			return
		}
		w.Write([]byte(`[{"sha":"deadbeef"}]`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	sha, err := c.HeadSHA(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "main")
	if err != nil || sha != "deadbeef" {
		t.Fatalf("%q %v", sha, err)
	}
	cmp, err := c.CompareRefs(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "a", "b")
	if err != nil || cmp.AheadBy != 1 || len(cmp.Files) != 1 {
		t.Fatalf("%+v %v", cmp, err)
	}
}

func TestListOpenPRs_PaginatesAndMaps(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("page") == "1" {
			full := make([]string, 50)
			for i := range full {
				full[i] = fmt.Sprintf(`{"number":%d,"title":"pr","head":{"ref":"b%d","sha":"s%d"},"base":{"ref":"main","sha":"b"}}`, i, i, i)
			}
			w.Write([]byte("[" + strings.Join(full, ",") + "]"))
			return
		}
		w.Write([]byte(`[{"number":7,"title":"last","html_url":"u","head":{"ref":"tail","sha":"ts"},"base":{"ref":"main","sha":"b"}}]`))
	}))
	defer srv.Close()

	c := gitea.New(srv.URL, "tok", srv.Client())
	out, err := c.ListOpenPRs(context.Background(), forge.Repo{Owner: "o", Name: "r"})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 pages, got %d", calls)
	}
	if len(out) != 51 || out[50].Number != 7 || out[50].HeadBranch != "tail" {
		t.Fatalf("mapping wrong: %+v", out[50])
	}
}

func TestCommitStatuses_MapsGateContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/o/r/statuses/sha" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`[{"context":"Lighthouse Merge Status","status":"success","target_url":"http://l/merge/status","updated_at":"2026-01-01T00:00:00Z"}]`))
	}))
	defer srv.Close()

	c := gitea.New(srv.URL, "tok", srv.Client())
	out, err := c.CommitStatuses(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "sha")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Context != "Lighthouse Merge Status" || out[0].State != "success" {
		t.Fatalf("gate context did not map: %+v", out)
	}
}

func TestAdminSurface_PermissionVocabularyMaps(t *testing.T) {
	var gotPerm string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/repos/o/r/collaborators/bot" && r.Method == "PUT" {
			b, _ := io.ReadAll(r.Body)
			var in map[string]string
			_ = json.Unmarshal(b, &in)
			gotPerm = in["permission"]
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/api/v1/user" {
			w.Write([]byte(`{"login":"gitea-admin"}`))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "tok", srv.Client())
	if err := c.AddCollaborator(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "bot", "push"); err != nil {
		t.Fatal(err)
	}
	if gotPerm != "write" {
		t.Fatalf("push did not map to write, got %q", gotPerm)
	}
	who, err := c.AuthenticatedUser(context.Background())
	if err != nil || who != "gitea-admin" {
		t.Fatalf("who=%q err=%v", who, err)
	}
}

func TestAdminSurface_CreateOrgRepoAndUser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/user/repos" && r.Method == "POST":
			w.Write([]byte(`{"full_name":"me/mine"}`))
		case r.URL.Path == "/api/v1/orgs/it-test/repos" && r.Method == "POST":
			w.Write([]byte(`{"full_name":"it-test/theirs"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "tok", srv.Client())
	ur, err := c.CreateUserRepo(context.Background(), "mine", "d", true, true)
	if err != nil || ur.Owner != "me" || ur.Name != "mine" {
		t.Fatalf("ur=%+v err=%v", ur, err)
	}
	or, err := c.CreateOrgRepo(context.Background(), "it-test", "theirs", "d", true, true)
	if err != nil || or.Owner != "it-test" || or.Name != "theirs" {
		t.Fatalf("or=%+v err=%v", or, err)
	}
}

// A ba-question Issue posted from the CLI is a POST to the forge's issues endpoint with the
// label that makes it the BA queue — and the forge's answer (its number and URL) is what the
// caller reports to the person who filed it.
//
// THE LABELS GO AS IDS. Gitea's CreateIssueOption.labels is []int64, so a name sent as a
// string is a 409 from the forge ("cannot unmarshal string into Go struct field
// CreateIssueOption.labels of type int64"). Each name is resolved against the repository's
// own label list first.
//
// proven-by: TestCreateIssueResolvesLabelNamesToIDs
func TestCreateIssueResolvesLabelNamesToIDs(t *testing.T) {
	var gotMethod, gotPath string
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/labels") {
			w.Write([]byte(`[{"id":4,"name":"ba-question"},{"id":7,"name":"size/S"}]`))
			return
		}
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"number":9,"title":"t","body":"b","state":"open","html_url":"https://f/o/r/issues/9","labels":[{"name":"ba-question"}]}`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	is, err := c.CreateIssue(context.Background(), forge.Repo{Owner: "customer17", Name: "plan-catalog"}, "t", "b", []string{"ba-question"})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || !strings.HasSuffix(gotPath, "/repos/customer17/plan-catalog/issues") {
		t.Fatalf("%s %s", gotMethod, gotPath)
	}
	if got["title"] != "t" || got["body"] != "b" {
		t.Fatalf("body sent = %v", got)
	}
	ls, _ := got["labels"].([]any)
	if len(ls) != 1 || ls[0] != float64(4) {
		t.Fatalf("labels sent = %v, want the label id 4", got["labels"])
	}
	if is.Number != 9 || is.URL != "https://f/o/r/issues/9" {
		t.Fatalf("issue = %+v", is)
	}
}

// A LABEL THE REPOSITORY DOES NOT DEFINE IS NAMED, NOT SILENTLY DROPPED: an Issue filed
// without the ba-question label never enters the BA queue.
//
// proven-by: TestCreateIssueRefusesAnUndefinedLabel
func TestCreateIssueRefusesAnUndefinedLabel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/labels") {
			w.Write([]byte(`[{"id":4,"name":"size/S"}]`))
			return
		}
		t.Errorf("an issue was created despite an undefined label: %s", r.URL.Path)
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	_, err := c.CreateIssue(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "t", "b", []string{"ba-question"})
	if err == nil || !strings.Contains(err.Error(), "ba-question") {
		t.Fatalf("err = %v, want one naming the label", err)
	}
}

// THE /ba QUEUE IS A CROSS-REPOSITORY LABEL SEARCH, and Gitea's /repos/issues/search is the
// `gh search issues` equivalent: rows carry the repository they belong to, and a pull request
// is told apart by a non-null `pull_request` (an issue and a PR share one number space).
//
// proven-by: TestSearchIssuesCarriesTheRepoLabelsAndIsPR
func TestSearchIssuesCarriesTheRepoLabelsAndIsPR(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		if !strings.HasSuffix(r.URL.Path, "/repos/issues/search") {
			t.Errorf("path = %s, want /repos/issues/search", r.URL.Path)
		}
		w.Write([]byte(`[
		 {"number":12,"title":"ba-question: FX","state":"open","html_url":"u12",
		  "repository":{"full_name":"customer17/plan-catalog"},"labels":[{"name":"ba-question"}],
		  "pull_request":null},
		 {"number":11,"title":"research: finding","state":"open","html_url":"u11",
		  "repository":{"full_name":"customer17/plan-catalog"},"labels":[{"name":"ba-question"}],
		  "pull_request":{"merged":false}}
		]`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	got, err := c.SearchIssues(context.Background(), []string{"ba-question", "feature-request"}, "open")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2", len(got))
	}
	if got[0].Repo != "customer17/plan-catalog" || got[0].IsPR {
		t.Fatalf("issue row = %+v", got[0])
	}
	if !got[1].IsPR {
		t.Fatalf("the PR row is not marked: %+v", got[1])
	}
	if len(got[0].Labels) != 1 || got[0].Labels[0] != "ba-question" {
		t.Fatalf("labels = %v", got[0].Labels)
	}
	for _, want := range []string{"state=open", "labels=ba-question%2Cfeature-request"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q is missing %q", gotQuery, want)
		}
	}
}

// The head-ref a REAL Forgejo pull request reports. Measured on customer17, 2026-12-17:
//
//	"head": {"ref": "refs/pull/2/head", "label": "docs/how-it-is-verified", "sha": "b58e50dd…"}
//
// HeadBranch must be the branch NAME, not the synthetic pull ref: the orchestrator's
// head-ref guard compares it with the AgentRun's headBranch and refuses to resolve the
// PR's outcome when they differ, and FindOpenPRByHead matches it against a pushed branch.
func TestPullRequestHeadBranch_ResolvedFromForgejoPullRef(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"number":2,"state":"open","merged":true,
		   "head":{"ref":"refs/pull/2/head","label":"docs/how-it-is-verified","sha":"b58e50dd"},
		   "base":{"ref":"main","sha":"2a176d73"}}`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	pr, err := c.GetPullRequest(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if pr.HeadBranch != "docs/how-it-is-verified" {
		t.Fatalf("HeadBranch = %q, want the branch name, not the pull ref", pr.HeadBranch)
	}
	if pr.BaseBranch != "main" {
		t.Fatalf("BaseBranch = %q", pr.BaseBranch)
	}
}

// A GitHub-shaped head.ref (a plain branch name) is unchanged, and an owner-prefixed
// label still yields the branch name alone.
func TestPullRequestHeadBranch_PlainRefAndOwnerLabel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pulls/1") {
			w.Write([]byte(`{"number":1,"head":{"ref":"feat/x"},"base":{"ref":"main"}}`))
			return
		}
		w.Write([]byte(`{"number":2,"head":{"ref":"refs/pull/2/head","label":"org:feat/y"},"base":{"ref":"main"}}`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	pr, err := c.GetPullRequest(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 1)
	if err != nil || pr.HeadBranch != "feat/x" {
		t.Fatalf("plain ref: %q %v", pr.HeadBranch, err)
	}
	pr, err = c.GetPullRequest(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 2)
	if err != nil || pr.HeadBranch != "feat/y" {
		t.Fatalf("owner-prefixed label: %q %v", pr.HeadBranch, err)
	}
}

// FindOpenPRByHead must match the branch on the same resolved value, or EnsurePR never
// adopts and opens a duplicate pull request on every retry.
func TestFindOpenPRByHead_MatchesForgejoPullRef(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"number":3,"state":"open","head":{"ref":"other","label":"other"},"base":{"ref":"main"}},
		                 {"number":8,"state":"open","head":{"ref":"refs/pull/8/head","label":"feat"},"base":{"ref":"main"}}]`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	pr, err := c.FindOpenPRByHead(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "feat")
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 8 {
		t.Fatalf("matched wrong PR: %d", pr.Number)
	}
}

// FindPRByHead is the same match on the same resolved value: the "all" state lookup is what
// pr_context falls back to when the run carries no targetPR, and a Forgejo PR's head.ref is
// refs/pull/<n>/head with the branch in head.label.
func TestFindPRByHead_MatchesForgejoPullRef(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"number":2,"state":"closed","merged":true,"head":{"ref":"refs/pull/2/head","label":"docs/how-it-is-verified"},"base":{"ref":"main"}}]`))
	}))
	defer srv.Close()
	c := gitea.New(srv.URL, "t", srv.Client())
	pr, err := c.FindPRByHead(context.Background(), forge.Repo{Owner: "o", Name: "r"}, "docs/how-it-is-verified", forge.StateAll)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 2 || !pr.Merged || pr.HeadBranch != "docs/how-it-is-verified" {
		t.Fatalf("wrong PR: %+v", pr)
	}
}

// Forgejo takes label IDS, not names, on the add-labels endpoint — a name sent as a string is a 409
// — so AddIssueLabels resolves each name on the repo's label list first.
//
// proven-by: TestAddIssueLabels_Gitea_SendsLabelIDs
func TestAddIssueLabels_Gitea_SendsLabelIDs(t *testing.T) {
	var attached []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/labels"):
			w.Write([]byte(`[{"id":11,"name":"test-regression"}]`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues/4/labels"):
			var in struct {
				Labels []any `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Fatalf("decode: %v", err)
			}
			attached = in.Labels
			w.Write([]byte(`[{"id":11,"name":"test-regression"}]`))
		case r.Method == http.MethodGet:
			w.Write([]byte(`{"number":4,"labels":[{"name":"test-regression"}]}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	c := gitea.New(srv.URL, "t", srv.Client())
	got, err := c.AddIssueLabels(context.Background(), forge.Repo{Owner: "o", Name: "r"}, 4, []string{"test-regression"})
	if err != nil {
		t.Fatal(err)
	}
	if len(attached) != 1 || fmt.Sprint(attached[0]) != "11" {
		t.Fatalf("attached labels = %v, want the id 11", attached)
	}
	if len(got.Labels) != 1 || got.Labels[0] != "test-regression" {
		t.Fatalf("issue labels = %v", got.Labels)
	}
}

// A label the repo does not define is created by EnsureLabel, so a consumer's label does not fail
// the issue it was meant to route.
//
// proven-by: TestEnsureLabel_Gitea_CreatesWhatIsMissing
func TestEnsureLabel_Gitea_CreatesWhatIsMissing(t *testing.T) {
	var created []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Write([]byte(`[{"id":1,"name":"bug"}]`))
		case http.MethodPost:
			var in map[string]any
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Fatalf("decode: %v", err)
			}
			created = append(created, in)
			w.Write([]byte(`{"id":2,"name":"test-regression"}`))
		}
	}))
	defer srv.Close()

	c := gitea.New(srv.URL, "t", srv.Client())
	repo := forge.Repo{Owner: "o", Name: "r"}
	if err := c.EnsureLabel(context.Background(), repo, "test-regression", "ededed", ""); err != nil {
		t.Fatal(err)
	}
	if len(created) != 1 || created[0]["name"] != "test-regression" {
		t.Fatalf("created = %v, want the missing label", created)
	}
	if err := c.EnsureLabel(context.Background(), repo, "bug", "ededed", ""); err != nil {
		t.Fatal(err)
	}
	if len(created) != 1 {
		t.Fatalf("EnsureLabel created an existing label: %v", created)
	}
}

// UpdateIssue and CloseIssue are one PATCH endpoint on Forgejo too; the body each sends is the
// whole difference.
//
// proven-by: TestUpdateIssueAndCloseIssue_Gitea_PatchTheIssue
func TestUpdateIssueAndCloseIssue_Gitea_PatchTheIssue(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("method = %s, want PATCH", r.Method)
		}
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Fatalf("decode: %v", err)
		}
		bodies = append(bodies, in)
		w.Write([]byte(`{"number":4,"state":"closed","body":"b"}`))
	}))
	defer srv.Close()

	c := gitea.New(srv.URL, "t", srv.Client())
	repo := forge.Repo{Owner: "o", Name: "r"}
	if _, err := c.UpdateIssue(context.Background(), repo, 4, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CloseIssue(context.Background(), repo, 4); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || bodies[0]["body"] != "b" || bodies[1]["state"] != "closed" {
		t.Fatalf("PATCH bodies = %v", bodies)
	}
}
