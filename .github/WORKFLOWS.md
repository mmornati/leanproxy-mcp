# GitHub Workflows

What runs in `.github/workflows/`, and the rules these workflows follow.

## Overview

| Workflow | Trigger | Purpose |
|----------|---------|---------|
| `test.yml` | Push to `main`, pull requests | Go tests with the race detector, code mode tests, benchmark harness |
| `lint.yml` | Push to `main`, pull requests | `golangci-lint`, `gosec`, `govulncheck`; an unreachable-code report that does not block |
| `docs.yml` | Push to `main` that changes the documentation, manual | Builds the site with `mkdocs build --strict` and deploys it to GitHub Pages |
| `release.yml` | A GitHub release is created | Builds the archives with GoReleaser, then attests their build provenance |
| `homebrew-formula-update.yml` | A GitHub release is published, manual | Checks the archives and opens a pull request that updates the formula |
| `publish-vscode.yml` | Tag `vscode-v*`, manual | Packages the VS Code extension; publishes it for a tag |
| `bmad-epics-sync.yml` | Push to `main` that changes `_bmad-output/planning-artifacts/epics.md`, manual | Creates the epic issues |
| `bmad-stories-sync.yml` | Push to `main` that changes `_bmad-output/implementation-artifacts/*.md`, after the epics sync, manual | Creates or comments the story issues |
| `bmad-story-delivery.yml` | Pull request or push that changes a story file, manual | Links an implemented story to its pull request, or closes its issue |
| `bmad-rebuild-mapping.yml` | Manual | Rebuilds `_bmad-output/.issue-mapping.json` from the existing issues |
| `bmad-sync-tests.yml` | Changes to `.github/tests/`, `.github/scripts/` or `.github/workflows/` | Tests the BMad scripts |

`.github/dependabot.yml` is not a workflow: it keeps the dependencies and the
action pins up to date.

## Cached test results

The `test` job of `test.yml` saves Go's build cache on every commit
(`actions/cache`, keyed on the commit, restored from the latest entry). The
cache also holds `go test` results: a package whose code, test files and
opened files have not changed since a saved run is reported `(cached)` and
does not run again.

- Go reuses a result only if every file the tests opened kept its size and
  modification time. A checkout stamps every file with the time of the
  checkout, so `.github/scripts/content_mtimes.py` first gives each tracked
  file a time derived from its git blob hash.
- A package whose tests import `os/exec` always runs (`-count=1`): the
  programs it starts (`go build`, the proxy binary, `go list`) read files that
  Go's test cache does not see. The job lists these packages from
  `go list`, so a new test that starts a program is covered without editing
  the workflow.
- The two groups run in parallel and write `coverage.out` and
  `coverage-fresh.out`; both are sent to Codecov.
- To force a full run, delete the `gobuild-test-` caches on the repository's
  Actions caches page (`gh cache delete --all` also works) and re-run the job.

## Making a release

1. Create a GitHub release with a tag such as `v1.5.0`. `release.yml` builds
   the macOS and Linux archives, uploads them with `checksums.txt`, and
   attests them.
2. `homebrew-formula-update.yml` starts at the same time. It waits up to ten
   minutes for the archives and for their attestation, and checks both. If
   the provenance cannot be verified, it fails and the formula stays as it
   is. To run it again, start it by hand with the version.
3. Merge the pull request it opens. `brew upgrade` offers the new version
   after that.

Anybody can check an archive:

```bash
gh attestation verify <archive> --repo mmornati/leanproxy-mcp
```

## BMad sync

These workflows copy the BMad planning files to GitHub issues.

```
.github/
├── scripts/
│   ├── bmad_epics_sync.py       # Epics to issues
│   ├── bmad_stories_sync.py     # Stories to issues
│   ├── bmad_story_delivery.py   # Links or closes the issue of an implemented story
│   ├── bmad_rebuild_mapping.py  # Rebuilds the mapping file
│   ├── bmad_sync_lib.py         # Shared functions and GitHub API calls
│   ├── validate_story.py
│   └── requirements.txt
└── tests/                       # Unit tests and fixtures
```

| File changed | Action |
|--------------|--------|
| `planning-artifacts/epics.md` | Creates an issue for each epic that has none, once the file is validated (step 4) |
| `implementation-artifacts/{story}.md`, new | Creates the story issue and links it to its epic as a sub-issue |
| `implementation-artifacts/{story}.md`, modified | Adds or updates one "BMad Source Changed" comment on the issue |

New issues get the label `bmad`. The mapping from files to issues is kept in
`_bmad-output/.issue-mapping.json`, which the workflows commit.

Run the tests locally:

```bash
python3 -m venv .venv
source .venv/bin/activate
pip install --require-hashes -r .github/tests/requirements.txt
pytest .github/tests/ -v
```

## Dependencies

| File | Contents |
|------|----------|
| `scripts/requirements.in` | Runtime: pyyaml |
| `tests/requirements.in` | Test: pyyaml + pytest + pytest-mock |
| `scripts/requirements.txt`, `tests/requirements.txt` | The same, pinned to exact versions with hashes |

CI installs the `.txt` files with `pip install --require-hashes`. Do not edit
them by hand: change the `.in` file and regenerate with the `uv pip compile`
command written at the top of each `.txt` file. The documentation site's
dependencies are pinned the same way in `.github/docs-requirements.in` and
`.github/docs-requirements.txt`.

## Supply chain rules for the workflows

- Every action is pinned to a full commit SHA, with its version in a trailing
  comment (`uses: owner/action@<sha> # v1.2.3`). Dependabot
  (`.github/dependabot.yml`) refreshes the pins every week.
- Every workflow starts with a read-only `permissions:` block; a job that
  writes asks for it itself.
- Nothing that comes from an event (tag name, input, branch name, title) is
  written inside a `run:` script: it goes through `env:` and is validated.
- `release.yml` builds in one job and attests in another. Only the attest job
  gets an OIDC token and it runs no third-party code.
