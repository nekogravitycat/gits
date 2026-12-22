package app

import (
	"context"

	"github.com/nekogravitycat/gits/internal/domain"
)

// StatusOptions are the flags specific to `gits status` (spec §7.2).
type StatusOptions struct {
	// Fetch updates remote-tracking refs first, trading milliseconds for accuracy.
	Fetch bool
	// NoDeps suppresses the dependency summary line appended to the report.
	NoDeps bool
}

// StatusResult is one status run, ready to be rendered by either output mode.
//
// Both renderers consume this same value, guaranteeing the equal-audiences rule: no fact a human
// sees on screen is absent from --json (spec §3.7).
type StatusResult struct {
	Repos   []domain.RepoStatus
	Skipped []domain.Excluded
	Summary domain.Summary

	// Network records whether this run talked to a remote.
	Network bool

	// Stale marks ahead/behind numbers computed from possibly-outdated local refs.
	//
	// NOTE: gits does not guess real numbers when offline; presenting stale counts as live ones is
	// the one thing the spec rules out (spec §6.9).
	Stale bool

	// Deps is the dependency tally appended to the report, nil when --no-deps was given.
	Deps *domain.DepSummary
}

// Status collects the state of every selected repo (spec §7.2). no-write repos are included:
// reading is not writing.
func Status(ctx context.Context, env *Env, g Global, opts StatusOptions) (*StatusResult, error) {
	m, err := env.LoadManifest()
	if err != nil {
		return nil, err
	}
	return StatusOf(ctx, env, g, opts, m)
}

// StatusOf runs a status pass against an already-loaded manifest, which `up` needs: it re-reads
// the manifest after syncing the root repo and reports against that list (spec §7.1).
func StatusOf(ctx context.Context, env *Env, g Global, opts StatusOptions, m *domain.Manifest) (*StatusResult, error) {
	selected, skipped, err := Select(m, g, domain.SelectOpts{})
	if err != nil {
		return nil, err
	}

	statuses := observeStage(ctx, env, g, m, selected, opts.Fetch, "checking")

	res := &StatusResult{
		Repos:   statuses,
		Skipped: skipped,
		Summary: domain.Summarize(statuses, len(skipped)),
		Network: opts.Fetch,
		Stale:   !opts.Fetch,
	}

	if !opts.NoDeps {
		// The dependency tally rides along with the command run every day, since nobody goes
		// looking for a command they have forgotten exists (spec §7.2).
		groups, derr := DepsOf(ctx, env, g, DepsOptions{}, m)
		if derr == nil {
			sum := domain.SummarizeDeps(groups)
			res.Deps = &sum
		} else {
			// CRITICAL: a dependency scan failing must not fail `status`; the primary answer is
			// still worth delivering.
			env.Log.Warnf("dependency summary unavailable: %v", derr)
		}
	}
	return res, nil
}

// Observe gathers the state of each repo concurrently, returning results in manifest order.
func Observe(ctx context.Context, env *Env, g Global, m *domain.Manifest, repos []domain.Repo, fetch bool) []domain.RepoStatus {
	return observeStage(ctx, env, g, m, repos, fetch, "")
}

// observeStage is Observe with an optional progress stage name.
//
// commit and push call Observe for a quick local status check and stay silent; only status's own
// pass (which can fetch across every repo) announces itself, so a stage name is opt-in.
func observeStage(ctx context.Context, env *Env, g Global, m *domain.Manifest, repos []domain.Repo, fetch bool, stage string) []domain.RepoStatus {
	fn := func(ctx context.Context, r domain.Repo) domain.RepoStatus {
		// Only status passes a stage, and only status reports pins: push and commit decide from
		// the raw branch facts.
		return observeRepo(ctx, env, m, r, fetch, stage != "")
	}
	if stage == "" {
		return mapRepos(ctx, g.Concurrency(), repos, fn, cancelledStatus)
	}
	env.Log.Progress(stage, 0, len(repos), "")
	defer env.Log.ProgressDone()
	return mapRepos(ctx, g.Concurrency(), repos, withProgress(env.Log, stage, len(repos), fn), cancelledStatus)
}

// cancelledStatus builds a status for a repo mapRepos never started because the run was
// interrupted while it was still waiting for a concurrency slot.
func cancelledStatus(r domain.Repo) domain.RepoStatus {
	return domain.RepoStatus{
		Name: r.Name, Path: r.EffectivePath(), Groups: r.Groups,
		Description: r.Description, NoWrite: r.NoWrite,
		State: domain.StateError, Code: domain.ErrInterrupted, Message: "interrupted before starting",
	}
}

// observeRepo inspects a single repo and derives its state.
func observeRepo(
	ctx context.Context, env *Env, m *domain.Manifest, r domain.Repo, fetch, pins bool,
) domain.RepoStatus {
	st := domain.RepoStatus{
		Name:          r.Name,
		Path:          r.EffectivePath(),
		Groups:        r.Groups,
		Description:   r.Description,
		NoWrite:       r.NoWrite,
		DefaultBranch: m.EffectiveBranch(r),
	}
	pinned := pins && r.Pinned()
	if pinned {
		st.Ref, st.DefaultBranch = r.Ref, ""
	}
	dir := env.Dir(r)

	exists, err := env.FS.DirExists(dir)
	if err != nil {
		return failStatus(st, domain.ErrGit, MessageOf(err), "")
	}
	if !exists {
		st.State = domain.StateMissing
		st.Code = domain.ErrMissingDir
		st.Message = "directory does not exist"
		st.Hint = "gits clone -r " + r.Name
		return st
	}
	st.Exists = true

	isRepo, err := env.Git.IsRepo(ctx, dir)
	if err != nil {
		return failStatus(st, CodeOf(err), MessageOf(err), "")
	}
	if !isRepo {
		st.State = domain.StateNotARepo
		st.Code = domain.ErrNotARepo
		st.Message = "directory exists but is not a git repository"
		st.Hint = "move " + st.Path + " aside, then: gits clone -r " + r.Name
		return st
	}
	st.IsRepo = true

	if fetch {
		ref := ""
		if pinned {
			ref = r.Ref
		}
		if err := fetchRefs(ctx, env, dir, m.EffectiveRemote(r), ref); err != nil {
			// CRITICAL: the caller asked for live data and could not have it; reporting stale
			// numbers as fresh is the dishonesty §3.6 rules out. Mark failed but keep every local
			// fact below, with a code saying whether a retry is worth attempting.
			obs, oerr := env.Git.Status(ctx, dir)
			if oerr == nil {
				applyObservation(&st, m, r, obs)
			}
			if pinned {
				clearBranchComparison(&st)
			}
			return failStatus(st, CodeOf(err), MessageOf(err), fetchHint(CodeOf(err), r.Name))
		}
		st.Fetched = true
	}

	obs, err := env.Git.Status(ctx, dir)
	if err != nil {
		return failStatus(st, CodeOf(err), MessageOf(err), "")
	}
	applyObservation(&st, m, r, obs)

	if pinned {
		return pinStatus(ctx, env, dir, st, obs.Head)
	}

	st.State = domain.DeriveState(domain.StatusFacts{
		Exists:      true,
		IsRepo:      true,
		Detached:    st.Detached,
		HasUpstream: st.Upstream != "",
		Ahead:       st.Ahead,
		Behind:      st.Behind,
		Dirty:       st.Dirty,
	})
	annotate(&st)
	return st
}

// clearBranchComparison drops what a pinned repo is not judged on (spec §7.2).
func clearBranchComparison(st *domain.RepoStatus) {
	st.OnDefaultBranch = false
	st.Upstream, st.Ahead, st.Behind = "", 0, 0
}

// pinStatus judges a pinned repo against its ref, from local objects only.
func pinStatus(ctx context.Context, env *Env, dir string, st domain.RepoStatus, head string) domain.RepoStatus {
	clearBranchComparison(&st)

	target, err := resolvePin(ctx, env, dir, st.Ref)
	if code := CodeOf(err); err != nil && code != domain.ErrRefNotFound && code != domain.ErrRefAmbiguous {
		return failStatus(st, code, MessageOf(err), "")
	}
	offRef := err != nil || head != target

	st.State = domain.DeriveState(domain.StatusFacts{
		Exists: true, IsRepo: true, Dirty: st.Dirty, Pinned: true, OffRef: offRef,
	})
	switch {
	case err != nil:
		st.Code, st.Message = CodeOf(err), MessageOf(err)
		st.Hint = "gits sync -r " + st.Name
	case st.Dirty.Tracked > 0:
		st.Code, st.Message = domain.ErrDirty, "modified while pinned"
		if offRef {
			st.Code, st.Message = domain.ErrOffRef, "not at "+st.Ref
		}
		st.Hint = inRepo(st.Path, "git stash")
	case offRef:
		st.Code, st.Message = domain.ErrOffRef, "not at "+st.Ref
		st.Hint = "gits sync -r " + st.Name
	}
	return st
}

// applyObservation copies the raw git observation onto the status value.
func applyObservation(st *domain.RepoStatus, m *domain.Manifest, r domain.Repo, obs RepoObservation) {
	st.Branch = obs.Branch
	st.Detached = obs.Detached
	st.Upstream = obs.Upstream
	st.Ahead = obs.Ahead
	st.Behind = obs.Behind
	st.Dirty = obs.Dirty
	st.OnDefaultBranch = obs.Branch != "" && obs.Branch == m.EffectiveBranch(r)
	if obs.HasSubmodules {
		clean := obs.SubmodulesClean
		st.SubmodulesClean = &clean
	}
}

// annotate attaches the code and next step for states that need one. Every unusual repo gets a
// runnable command: a human pastes it, an agent executes it (§6.6).
func annotate(st *domain.RepoStatus) {
	switch st.State {
	case domain.StateDetached:
		st.Code = domain.ErrDetached
		st.Message = "HEAD is detached"
		st.Hint = inRepo(st.Path, "git switch "+st.DefaultBranch)
	case domain.StateNoUpstream:
		st.Code = domain.ErrNoUpstream
		st.Message = "branch has no upstream"
		st.Hint = inRepo(st.Path, "git push -u origin "+st.Branch)
	case domain.StateDiverged:
		st.Code = domain.ErrDiverged
		st.Message = "diverged from upstream"
		st.Hint = inRepo(st.Path, "git rebase "+st.Upstream)
	case domain.StateClean, domain.StateDirty, domain.StateAhead, domain.StateBehind, domain.StateOffRef,
		domain.StateMissing, domain.StateNotARepo, domain.StateError:
		// Either healthy, or already annotated where the condition was detected.
	}
}

func failStatus(st domain.RepoStatus, code domain.ErrCode, msg, hint string) domain.RepoStatus {
	st.State = domain.StateError
	st.Code = code
	st.Message = msg
	st.Hint = hint
	return st
}

// fetchHint suggests a next step matched to why the fetch failed. See retryHint: never suggest
// retrying an auth failure.
func fetchHint(code domain.ErrCode, name string) string {
	switch code {
	case domain.ErrAuth:
		return "check credentials for " + name + " (retrying will not help)"
	case domain.ErrNetwork, domain.ErrTimeout:
		return "gits status --fetch -r " + name
	default:
		return ""
	}
}
