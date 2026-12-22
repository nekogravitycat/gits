package app

// Architecture Note (pinned repos, spec §5.7):
//   - `ref` is resolved as a tag first, then as a commit SHA. Branches never resolve.
//   - gits records the commit it detached at in the repo's local config (the pin mark). Without it,
//     removing `ref` could not be told apart from a HEAD the user detached by hand, which sync must
//     leave alone.

import (
	"context"
	"fmt"

	"github.com/nekogravitycat/gits/internal/domain"
)

func tagRef(name string) string { return "refs/tags/" + name }

// resolvePin turns a manifest ref into a commit SHA using only local objects.
func resolvePin(ctx context.Context, env *Env, dir, ref string) (string, error) {
	sha, ok, err := env.Git.ResolveRef(ctx, dir, tagRef(ref))
	if err != nil || ok {
		return sha, err
	}
	var commits []string
	if domain.IsCommitPrefix(ref) {
		if commits, err = env.Git.CommitsByPrefix(ctx, dir, ref); err != nil {
			return "", err
		}
	}
	switch len(commits) {
	case 1:
		return commits[0], nil
	case 0:
		return "", &Error{
			Code: domain.ErrRefNotFound, Exit: ExitFailure,
			Msg: fmt.Sprintf("ref %q is not a known tag or commit SHA", ref),
		}
	default:
		return "", &Error{
			Code: domain.ErrRefAmbiguous, Exit: ExitFailure,
			Msg: fmt.Sprintf("ref %q matches %d commits; use a longer SHA", ref, len(commits)),
		}
	}
}

// fetchRefs fetches the remote and, for a pinned repo whose ref is not a local tag, all tags: a
// plain fetch misses tags on commits no branch reaches.
//
// NOTE: a local tag is never re-fetched, so one moved upstream stays where it was.
func fetchRefs(ctx context.Context, env *Env, dir, remote, ref string) error {
	if err := env.Git.Fetch(ctx, dir, remote); err != nil {
		return err
	}
	if ref == "" {
		return nil
	}
	if _, ok, err := env.Git.ResolveRef(ctx, dir, tagRef(ref)); err != nil || ok {
		return err
	}
	if err := env.Git.FetchTags(ctx, dir, remote); err != nil {
		// Only transport failures: git also exits non-zero for a moved tag it refused to
		// overwrite, after writing the new ones.
		switch CodeOf(err) {
		case domain.ErrAuth, domain.ErrNetwork, domain.ErrTimeout:
			return err
		default:
			env.Log.Verbosef("fetching tags in %s: %v", dir, err)
		}
	}
	return nil
}

// markPin records the commit gits holds the repo at. Failing to is not failing the sync: the only
// loss is that removing `ref` will then need a manual switch.
func markPin(ctx context.Context, env *Env, r domain.Repo, sha string) {
	dir := env.Dir(r)
	if have, err := env.Git.PinMark(ctx, dir); err == nil && have == sha {
		return
	}
	if err := env.Git.SetPinMark(ctx, dir, sha); err != nil {
		env.Log.Warnf("%s: could not record the pinned commit: %v", r.Name, MessageOf(err))
	}
}

// skipIfUnreferenced refuses to move off a detached HEAD whose commits nothing else holds.
func skipIfUnreferenced(ctx context.Context, env *Env, r domain.Repo, head string) (RepoResult, bool) {
	referenced, err := env.Git.IsReferenced(ctx, env.Dir(r), head)
	if err != nil {
		return fail(r, err), true
	}
	if referenced {
		return RepoResult{}, false
	}
	return skip(r, domain.ErrDetached,
		"HEAD has commits no branch or tag contains; switching would lose them",
		inRepo(r.EffectivePath(), "git branch <name> HEAD")), true
}

// syncPinned moves a pinned repo to its ref. The caller has checked that it exists.
func syncPinned(ctx context.Context, env *Env, g Global, opts SyncOptions, m *domain.Manifest, r domain.Repo) RepoResult {
	dir := env.Dir(r)
	if err := fetchRefs(ctx, env, dir, m.EffectiveRemote(r), r.Ref); err != nil {
		return fail(r, err)
	}
	target, err := resolvePin(ctx, env, dir, r.Ref)
	if err != nil {
		return fail(r, err)
	}
	obs, err := env.Git.Status(ctx, dir)
	if err != nil {
		return fail(r, err)
	}

	out := base(r, ActionUpToDate)
	out.Branch = obs.Branch

	switch {
	case obs.Head == target:
		out.Message = "pinned " + r.Ref
		if obs.Detached && !g.DryRun {
			markPin(ctx, env, r, target)
		}
		return out
	case obs.Dirty.Tracked > 0:
		return skip(r, domain.ErrDirty,
			fmt.Sprintf("uncommitted changes in %d tracked file(s)", obs.Dirty.Tracked),
			inRepo(out.Path, "git stash"))
	case obs.Detached:
		if res, stop := skipIfUnreferenced(ctx, env, r, obs.Head); stop {
			return res
		}
	}

	if g.DryRun {
		out.Action = ActionPlanned
		out.Message = "would switch to " + r.Ref
		return out
	}
	if err := env.Git.SwitchDetach(ctx, dir, target); err != nil {
		return fail(r, err)
	}
	markPin(ctx, env, r, target)
	out.Action, out.Branch = ActionUpdated, ""
	out.Message = "switched to " + r.Ref

	if !opts.NoSubmodules {
		if err := env.Git.SubmoduleUpdate(ctx, dir); err != nil {
			return submoduleFailure(out, "switched to "+r.Ref, err)
		}
	}
	return out
}

// unpin returns a repo whose `ref` was removed to its branch, then syncs it as usual.
func unpin(
	ctx context.Context, env *Env, g Global, opts SyncOptions, m *domain.Manifest, r domain.Repo, head string,
) RepoResult {
	dir := env.Dir(r)
	branch := m.EffectiveBranch(r)

	if res, stop := skipIfUnreferenced(ctx, env, r, head); stop {
		return res
	}
	if g.DryRun {
		out := base(r, ActionPlanned)
		out.Message = "would switch back to " + branch
		return out
	}
	if err := env.Git.SwitchBranch(ctx, dir, branch); err != nil {
		return fail(r, err)
	}
	if err := env.Git.SetPinMark(ctx, dir, ""); err != nil {
		env.Log.Warnf("%s: could not clear the pinned commit: %v", r.Name, MessageOf(err))
	}
	done := "switched back to " + branch

	// Before reading status: a submodule still on the pin's commit would read as a local change.
	if !opts.NoSubmodules {
		if err := env.Git.SubmoduleUpdate(ctx, dir); err != nil {
			return submoduleFailure(base(r, ActionUpdated), done, err)
		}
	}
	obs, err := env.Git.Status(ctx, dir)
	if err != nil {
		return fail(r, err)
	}

	out := followBranch(ctx, env, g, opts, m, r, obs)
	switch {
	case out.Action == ActionUpToDate:
		out.Action, out.Message = ActionUpdated, done
	case out.Message != "":
		out.Message = done + "; " + out.Message
	}
	return out
}
