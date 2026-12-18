## Unreleased

### Added

- `gcs_fast_delete --all-versions`: new flag that permanently deletes every generation (live and noncurrent) of each matching object, for buckets with object versioning enabled. Works with both a `gs://` prefix and a file list (where only exact name matches are deleted). This does not affect soft-delete rules: buckets with soft-delete still allow undelete after `--all-versions` is used.
- `dockerx`: new command grouping Docker helpers. First subcommand is `dockerx compose down-all`, which lists every running Docker Compose project and runs `docker compose down` on each of them. Volumes are deleted by default (`--keep-volumes` to keep them), `--except` leaves given project name(s) running, and the list of affected projects is shown for confirmation before anything is deleted (`--yes` to skip, and required when not attached to a terminal).
- `go_bump --pr`: new flag that creates a dedicated bump branch, commits the dependency upgrade, and opens a pull request. Branch naming: single package uses `bump/<short>-to-<version>`; 2–3 packages use `bump/<short1>-<short2>[-<short3>]`; 4+ packages use `bump/dependencies`. If the branch already exists, the user is prompted for confirmation before it is deleted. The branch is pushed to the remote before `gh pr create` or a manual compare URL is shown.

### Changed

- `gh-manage-workflows`: `disable`/`enable` now gracefully skip GitHub-managed workflows (Dependabot, Pages, ... — API paths under `dynamic/`), which GitHub rejects with `HTTP 422`, printing the full path and the reason. A failing toggle no longer aborts the whole run: it is reported as a warning, the remaining workflows are processed, and the command exits non-zero at the end. `list` omits synthetic workflows and `list --all` shows the workflow path.

- `go_bump --pr` now validates that the package(s) you actually requested were upgraded by `go get`. When a requested package was already at the desired version (so only unrelated transitive dependencies got bumped), the command aborts the PR flow, lists what was/wasn't upgraded, and interactively asks whether to revert the unrelated `go.mod`/`go.sum` changes before returning to the original branch.

### Fixed

- `gcs_fast_delete` no longer reports success when deletes fail. The final count now reflects objects actually deleted (plus a failed count), each failure is printed to stderr, the run aborts on the first permission denied error (`403`/`401`) instead of silently skipping every object, the command exits non-zero when any delete failed, and logging now defaults to `info` so progress and retries are visible.
