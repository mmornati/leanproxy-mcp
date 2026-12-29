# BMad GitHub Sync Workflow

Automatically syncs BMad planning artifacts to GitHub Issues and Epics.

## Structure

```
.github/
├── scripts/
│   ├── bmad_sync.py          # Main sync script
│   └── requirements.txt      # Runtime dependencies (pyyaml)
├── tests/
│   ├── requirements.txt      # Test dependencies (includes scripts/requirements.txt)
│   ├── test_bmad_sync.py     # Unit tests (23 tests)
│   └── fixtures/
│       ├── epics-test.md     # Mock epics for testing
│       └── implementation-artifacts/
│           └── *.md          # Mock stories for testing
└── workflows/
    ├── bmad-sync.yml         # Sync workflow (triggered by _bmad-output/**)
    └── bmad-sync-tests.yml   # Test workflow (triggered by .github/** changes)
```

## How It Works

### Workflows

| Workflow | Trigger | Purpose |
|----------|---------|---------|
| `bmad-sync.yml` | Push to `_bmad-output/**/*.md` | Creates/updates GitHub issues |
| `bmad-sync-tests.yml` | Changes to `.github/` files | Runs tests + actionlint |

### File Actions

| File Changed | Action |
|--------------|--------|
| `planning-artifacts/epics.md` (new) | Creates Epic issue + Story issues as sub-issues |
| `planning-artifacts/epics.md` (modified) | Comments on existing Epic issue |
| `implementation-artifacts/{story}.md` (new) | Creates Story issue, links to Epic as sub-issue |
| `implementation-artifacts/{story}.md` (modified) | Comments on existing Story issue |

### Issue Tracking

Mappings are stored in `_bmad-output/.issue-mapping.json`:

```json
{
  "last_sync": "2026-05-01T12:00:00Z",
  "epics": {
    "1": { "issue_id": 123, "issue_number": 123, "title": "Epic 1" }
  },
  "stories": {
    "1-1-user-auth": { "issue_id": 124, "issue_number": 124, "parent_epic": "1" }
  }
}
```

### Labels

New issues are automatically labeled with `bmad` (created if not exists).

## Quickstart

### 1. Run Locally

```bash
# Create virtual environment (if not exists)
python3 -m venv .venv

# Activate virtual environment
source .venv/bin/activate  # Linux/macOS
# or: .\.venv\Scripts\Activate.ps1  # Windows

# Install dependencies (includes test deps)
pip install -r .github/tests/requirements.txt

# Run tests
pytest .github/tests/test_bmad_sync.py -v

# Run sync script (requires GITHUB_REPOSITORY and GITHUB_TOKEN env vars)
GITHUB_REPOSITORY=owner/repo GITHUB_TOKEN=your_token python .github/scripts/bmad_sync.py
```

### 2. Test the Workflow

Push a markdown file to `_bmad-output/` to trigger the sync workflow:

```bash
git add _bmad-output/planning-artifacts/epics.md
git commit -m "test: trigger bmad sync workflow"
git push
```

## BMad File Conventions

### Epics File (`planning-artifacts/epics.md`)

```markdown
# Epic 1: User Authentication

## Stories

### 1.1 User Login
Story description...
```

### Story Files (`implementation-artifacts/{epic}-{story}-{name}.md`)

```markdown
# Story 1-1: User Login
...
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

## Extending

To add new file types or behaviors, modify `.github/scripts/bmad_sync.py`:

- `process_epics_new()` / `process_epics_modified()` - Handle epics.md
- `process_story_new()` / `process_story_modified()` - Handle story files
- `create_issue()` / `add_comment()` / `link_sub_issue()` - GitHub API calls