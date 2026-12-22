package app_test

import (
	"context"
	"testing"

	"github.com/nekogravitycat/gits/internal/app"
	"github.com/nekogravitycat/gits/internal/domain"
)

const (
	pinnedSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	otherSHA  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func ref(r string) func(*domain.Repo) { return func(e *domain.Repo) { e.Ref = r } }

// onBranch is a repo following main, with v1 available as a local tag.
func onBranch() *fakeRepo {
	return &fakeRepo{
		exists: true, isRepo: true, branch: "main", head: otherSHA, upstream: "origin/main",
		refs:    map[string]string{"refs/tags/v1": pinnedSHA},
		commits: map[string]bool{pinnedSHA: true, otherSHA: true},
	}
}

func detachedAt(sha string) *fakeRepo {
	r := onBranch()
	r.branch, r.upstream, r.detached, r.head = "", "", true, sha
	return r
}

func TestSync_PinnedDecisionTable(t *testing.T) {
	dirty := onBranch()
	dirty.dirty = domain.Dirty{Tracked: 1}
	orphan := detachedAt(otherSHA)
	orphan.orphan = true
	remoteOnly := onBranch()
	remoteOnly.remoteTags, remoteOnly.refs = map[string]string{"v1": pinnedSHA}, nil
	branchName := onBranch()
	branchName.refs["develop"] = pinnedSHA
	ambiguous := onBranch()
	ambiguous.commits["aaaaaaab"] = true

	tests := []struct {
		name       string
		ref        string
		state      *fakeRepo
		wantAction app.Action
		wantCode   domain.ErrCode
		wantSwitch bool
	}{
		{"moves from the branch to the tag", "v1", onBranch(), app.ActionUpdated, "", true},
		{"moves between pins", "v1", detachedAt(otherSHA), app.ActionUpdated, "", true},
		{"stays when already at the ref", "v1", detachedAt(pinnedSHA), app.ActionUpToDate, "", false},
		{"fetches a tag the branch fetch missed", "v1", remoteOnly, app.ActionUpdated, "", true},
		{"accepts a short SHA", "aaaaaaa", onBranch(), app.ActionUpdated, "", true},
		{"keeps uncommitted changes", "v1", dirty, app.ActionSkipped, domain.ErrDirty, false},
		{"keeps unreferenced commits", "v1", orphan, app.ActionSkipped, domain.ErrDetached, false},
		{"reports an unknown ref", "v9", onBranch(), app.ActionFailed, domain.ErrRefNotFound, false},
		{"does not accept a branch", "develop", branchName, app.ActionFailed, domain.ErrRefNotFound, false},
		{"reports an ambiguous SHA", "aaaaaaa", ambiguous, app.ActionFailed, domain.ErrRefAmbiguous, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(repo("alpha", ref(tt.ref)))
			h.setRepo("alpha", tt.state)

			res, err := app.Sync(context.Background(), h.env, app.Global{}, app.SyncOptions{})
			if err != nil {
				t.Fatalf("Sync() = %v", err)
			}
			got, _ := resultFor(res.Repos, "alpha")
			if got.Action != tt.wantAction || got.Code != tt.wantCode {
				t.Errorf("got %q/%q (%s), want %q/%q", got.Action, got.Code, got.Message, tt.wantAction, tt.wantCode)
			}
			dir := h.dirOf("alpha")
			if switched := h.git.didCall("switch-detach:" + dir); switched != tt.wantSwitch {
				t.Errorf("switched = %v, want %v", switched, tt.wantSwitch)
			}
			if h.git.didCall("merge:" + dir) {
				t.Error("a pinned repo must never be merged")
			}
		})
	}
}

func TestSync_PinnedDryRunChangesNothing(t *testing.T) {
	h := newHarness(repo("alpha", ref("v1")))
	h.setRepo("alpha", onBranch())

	res, err := app.Sync(context.Background(), h.env, app.Global{DryRun: true}, app.SyncOptions{})
	if err != nil {
		t.Fatalf("Sync() = %v", err)
	}
	dir := h.dirOf("alpha")
	got, _ := resultFor(res.Repos, "alpha")
	if got.Action != app.ActionPlanned || h.git.didCall("switch-detach:"+dir) || h.git.didCall("mark:"+dir) {
		t.Errorf("got %+v, calls %v", got, h.git.calls)
	}
}

// Removing `ref` returns to the branch only for a HEAD gits itself detached.
func TestSync_Unpin(t *testing.T) {
	for _, tt := range []struct {
		name string
		mark string
		want bool
	}{
		{"pinned by gits", pinnedSHA, true},
		{"detached by hand", "", false},
		{"moved since gits pinned it", otherSHA, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(repo("alpha"))
			state := detachedAt(pinnedSHA)
			state.pinMark = tt.mark
			h.setRepo("alpha", state)

			res, err := app.Sync(context.Background(), h.env, app.Global{}, app.SyncOptions{})
			if err != nil {
				t.Fatalf("Sync() = %v", err)
			}
			got, _ := resultFor(res.Repos, "alpha")
			switched := h.git.didCall("switch-branch:" + h.dirOf("alpha"))
			if switched != tt.want {
				t.Fatalf("switched = %v, want %v (%+v)", switched, tt.want, got)
			}
			if !tt.want && got.Code != domain.ErrDetached {
				t.Errorf("Code = %q, want %q", got.Code, domain.ErrDetached)
			}
		})
	}
}

func TestStatus_Pinned(t *testing.T) {
	dirty := detachedAt(pinnedSHA)
	dirty.dirty = domain.Dirty{Tracked: 1}

	for _, tt := range []struct {
		name  string
		ref   string
		state *fakeRepo
		want  domain.RepoState
		code  domain.ErrCode
	}{
		{"at the ref", "v1", detachedAt(pinnedSHA), domain.StateClean, ""},
		{"elsewhere", "v1", onBranch(), domain.StateOffRef, domain.ErrOffRef},
		{"modified", "v1", dirty, domain.StateDirty, domain.ErrDirty},
		{"unknown ref", "v9", onBranch(), domain.StateOffRef, domain.ErrRefNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// no-write, as in the motivating case: its local changes still count.
			h := newHarness(repo("alpha", ref(tt.ref), noWrite))
			state := *tt.state
			state.behind = 4
			h.setRepo("alpha", &state)

			res, err := app.Status(context.Background(), h.env, app.Global{}, app.StatusOptions{NoDeps: true})
			if err != nil {
				t.Fatalf("Status() = %v", err)
			}
			got := res.Repos[0]
			if got.State != tt.want || got.Code != tt.code || got.Ref != tt.ref {
				t.Errorf("got %q/%q ref %q", got.State, got.Code, got.Ref)
			}
			if got.Behind != 0 || got.DefaultBranch != "" {
				t.Errorf("pinned repo compared with a branch: %+v", got)
			}
			if attention := res.Summary.NeedsAttention(); attention != (tt.want != domain.StateClean) {
				t.Errorf("NeedsAttention = %v", attention)
			}
			if h.git.didCall("fetch:" + h.dirOf("alpha")) {
				t.Error("status must stay offline")
			}
		})
	}
}

// The fake's clone yields an empty object store, so no ref resolves in it.
func TestClone_UnresolvableRefLeavesNothingBehind(t *testing.T) {
	h := newHarness(repo("alpha", ref("v9")))
	h.remove("alpha")

	res, err := app.Clone(context.Background(), h.env, app.Global{Yes: true}, app.CloneOptions{})
	if err != nil {
		t.Fatalf("Clone() = %v", err)
	}
	got, _ := resultFor(res.Repos, "alpha")
	if got.Action != app.ActionFailed || got.Code != domain.ErrRefNotFound {
		t.Errorf("got %+v", got)
	}
	if h.fs.dirs[h.dirOf("alpha")] {
		t.Error("the unfinished clone was left on disk")
	}
}

func TestPush_PinnedRepoAtRestIsNotAProblem(t *testing.T) {
	h := newHarness(repo("alpha", ref("v1")))
	h.setRepo("alpha", detachedAt(pinnedSHA))

	res, err := app.Push(context.Background(), h.env, app.Global{Yes: true}, app.PushOptions{})
	if err != nil {
		t.Fatalf("Push() = %v", err)
	}
	got, _ := resultFor(res.Repos, "alpha")
	if got.Action != app.ActionUpToDate || res.Summary.NeedsAttention() {
		t.Errorf("got %+v", got)
	}
}

func TestAdd_RefusesAnInvalidPinBeforeWriting(t *testing.T) {
	h := newHarness(repo("alpha"))
	entry := repo("beta", ref("v1"))
	entry.Branch = "main"

	if _, err := app.Add(context.Background(), h.env, app.Global{}, app.AddOptions{Repo: entry}); err == nil {
		t.Fatal("Add() accepted ref together with branch")
	}
	if len(h.store.added) != 0 {
		t.Errorf("wrote %+v", h.store.added)
	}
}

// A pinned canonical repo has no branch to be behind: its ref is the baseline.
func TestDeps_PinnedCanonicalUsesItsRef(t *testing.T) {
	h := newHarness(repo("app"), repo("lib", ref("v1")))
	h.setRepo("lib", detachedAt(pinnedSHA))
	h.setRepo("app", &fakeRepo{
		exists: true, isRepo: true,
		submodules: []domain.Submodule{{Path: "lib", URL: "https://host/lib.git", SHA: pinnedSHA}},
	})

	groups, err := app.Deps(context.Background(), h.env, app.Global{}, app.DepsOptions{})
	if err != nil {
		t.Fatalf("Deps() = %v", err)
	}
	pin := groups[0].Pins[0]
	if pin.Verdict != domain.PinUpToDate || pin.BaselineSource != domain.BaselineRefPin {
		t.Errorf("got %+v", pin)
	}
}
