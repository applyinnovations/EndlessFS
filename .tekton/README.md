# EndlessFS xlab pipelines

These Pipelines-as-Code definitions run CI and release work on the xlab
bare-metal Talos Linux cluster. They do not deploy EndlessFS and do not use the
GKE cluster that hosts `drive.endlessfs.com`.

| File | Trigger | Purpose |
| --- | --- | --- |
| `endlessfs-ci.yaml` | pull request to `main` or `gh-readonly-queue/main/*` push | Nix checks, browser tests and advisory freshness, in parallel |
| `endlessfs-container.yaml` | `main` push, or a `ci/endlessfs-container/<ISSUE>/<sha>` rerun branch on `main`'s head | Publish immutable commit and `edge` OCI tags |
| `endlessfs-release.yaml` | `vMAJOR.MINOR.PATCH` tag push | Re-verify, publish release OCI tags, create the GitHub release, and upload every Nix release artifact |
| `endlessfs-darwin-smoke.disabled.yaml` | none | Deprecated, inert record for the retired Darwin smoke job |

All active runs run in xlab's `tekton-buildkit` namespace on the standard v1
Tasks only: `nix-v1` (every Nix job, in clone mode), `oci-publish-v1` (the only
registry credential), `nix-cache-publish-v1` (the only Nix cache pusher) and
`require-default-branch-head-v1` (the `ci/` rerun branch guard).
Each `nix-v1` pod clones the exact commit into its own pod-local executable
`emptyDir` (with `basic-auth` mounted only in `nix-v1`'s central clone step,
never in the step that runs repository code), has its own Nix store and
scratch, builds every derivation with `sandbox = true` and no fallback, is
privileged only inside a pod user namespace
(`taskRunSpecs[].podTemplate.hostUsers: false`, enforced by admission) and
holds no publishing credentials. Stores come from xlab's shared Nix cache; push
runs (`main`, tags) upload the paths it lacks to the Garage `ci-handoff` bucket
(`CACHE_HANDOFF: "true"`, `serviceAccountName: ci-handoff`, Secret
`ci-handoff`), and `publish-cache` in `finally`, running as
`nix-cache-publisher`, downloads and pushes them without a `nix-cache-export`
PVC. All three active pipelines (`endlessfs-ci.yaml`, `endlessfs-container.yaml`
and `endlessfs-release.yaml`) bind zero PVCs and leave `nodeSelector` unset so
every pod schedules on whichever worker has room.

Pull-request and merge-queue CI runs `nix-v1` Tasks directly in clone mode: `checks` (`nix flake check`: every static check plus the plain and
race Go test runs; 6 CPU/12 GiB, bursting to 12 CPU/24 GiB), `e2e`
(`nix run .#test-e2e`, Chromium; 4 CPU/6 GiB, which schedules beside other CI on sirius, bursting to 16 CPU/16 GiB) and
`security-freshness` (the online advisory scan). `checks` and
`security-freshness` run in parallel; `e2e` follows `checks`, because the browser
tests act against wall-clock deadlines and starved beside the Go test runs. `nix run .#pr-check` is the
local fast subset of `checks` and is not run again in CI.

Only code on `main` reaches the shared Nix cache: `endlessfs-container.yaml`
(push to `main`) and `endlessfs-release.yaml` (version tags) publish it.
`endlessfs-ci.yaml` binds no `cache-handoff` workspace and has no
`publish-cache` Task, because its pull-request and merge-queue runs build code
that is not on `main` yet. The pipeline policy check requires this, and the
xlab admission policy `tekton-nix-cache-publish-trusted-events` denies cache
publishing from merge-queue branches.

## Rerunning `endlessfs-container`

To rerun a failed `endlessfs-container-` check on `main`, push branch
`ci/endlessfs-container/<ISSUE>/<sha>` pointing at `<sha>` (deployments
`clusters/xlab/manifests/tekton/README.md`, "Re-run a check on the default
branch"). Its first task,
`guard` (`require-default-branch-head-v1`), fails the run unless `<sha>` is
`main`'s head, and every other task waits for it, so a `ci/` branch never
publishes a commit that is not on `main`. Because
`tekton-nix-cache-publish-trusted-events` denies `ci-handoff` and
`nix-cache-publisher` pods on `ci/` branches, `build`, `release-cache`,
`publish` and `publish-cache` run only for `main`; a `ci/` rerun runs
`build-rerun` and `publish-rerun` as `tekton-build-sa` without `CACHE_HANDOFF`
or the `cache-handoff` workspace. The pipeline policy checks all of these
boundaries.

## Authentication boundary

No step that runs repository code holds a publishing or staging credential.
Building and publishing are separate Tasks that hand off artifacts by digest
through `registry.xlab.now/staging/endlessfs/` (`registry-staging`, mounted only
in post-build/pre-release transfer steps) with zero PVCs:

- `endlessfs-container`: `build` (`nix-v1`, `IMAGE=.#container`,
  `STAGE_NAME=endlessfs`) runs the advisory freshness check and stages the built
  image by digest in `nix-v1`'s post-build `stage-image` step; `publish`
  (`oci-publish-v1`) pulls `SOURCE_IMAGE` using `staging-registry`
  (`--src-authfile`) and copies it by digest to GHCR using `ghcr-docker-config`
  (`--dest-authfile`), verifying the commit SHA, `sha-<commit>` and `edge` tags
  all match the staged manifest digest.
- `endlessfs-release`: `verify`, `build` and `build-release-assets` (`nix-v1`)
  run side by side. `build` builds and stages `.#container`
  (`STAGE_NAME=endlessfs`); `build-release-assets` runs `nix run .#release-assets`,
  packing the pure-data `.#release` files into a minimal single-layer Docker
  archive that `nix-v1` stages by digest (`STAGE_NAME=release-assets`). All
  three run as `ci-handoff`, so cluster admission
  (`tekton-taskruns-use-central-tasks`) forbids `podTemplate.env` on their
  TaskRuns. Instead, each fetches only the pushed tag ref via `nix-v1`'s
  `ADDITIONAL_REFSPECS` (`+refs/tags/$(params.release_tag):refs/tags/$(params.release_tag)`,
  validated by the central `git-clone` StepAction with `--no-tags`), derives
  and exports `RELEASE_TAG` from `git tag --points-at HEAD`, and validates it
  first (`nix run .#release-check-tag`): Tekton pastes `$(params...)` into
  script text before the shell parses it, so a crafted tag could otherwise run
  shell. The pipeline policy rejects `$(params...)`, `$(tasks...)`,
  `$(context...)` and `{{ ... }}` in any `SCRIPT`, and enforces the
  `tekton-taskruns-use-central-tasks` `podTemplate` restriction on special CI
  ServiceAccounts. After `verify` and `build`
  pass, `publish-image` (`oci-publish-v1`) copies `SOURCE_IMAGE` to GHCR for the
  commit SHA, `vX.Y.Z` and `latest` tags; then `github-release` creates the
  release with generated notes (or, on a rerun, replaces its assets). That
  inline Task isolates credentials per step: `fetch-assets` holds only
  `staging-registry` to pull the pure-data OCI artifact by digest into a
  pod-local `emptyDir`; `unpack-assets` holds no credentials and verifies OCI
  blob digests and `SHA256SUMS` before extracting flat regular files; `release`
  holds only the PaC App token and uploads those files read-only.

`oci-publish-v1` reads `ghcr-push-credentials` (GHCR, classic PAT with only
`write:packages`; GHCR rejects App tokens) and `registry-staging` (scoped to
`staging/` on `registry.xlab.now`). The App token in the per-run PaC Secret is
used for cloning and, in `github-release`'s `release` step, for release creation
and asset upload; the App needs `contents: write`. None of these publishing or
staging credentials are bound in pull-request or merge-queue CI. `nix run
.#pipeline-policy` enforces these boundaries.

Applying `.github/rulesets/*.json` remains an
explicit administrator action with a separate, short-lived Administration token
through `nix run .#repository-policy -- apply`.

## Darwin retirement

The Darwin file is deliberately a `Pipeline`, not a `PipelineRun`. It has no
`pipelinesascode.tekton.dev/on-*` annotation and no active definition references
it. Its only possible manual behavior is a Linux deprecation message. It does
not reference xlab's `namespace-macos-fastlane` task or any Namespace CLI,
credential, cache, or runner, so ordinary PaC events cannot allocate a Mac.

## Cutover evidence

The xlab cutover (on the since-retired shared-store Tasks) was proven on 2026-08-19 before GitHub Actions retirement:

- xlab-deployments PR 62 installed the optional, read-only package-auth
  workspace on `nix-run-github-v2` and the SOPS-managed
  `github-packages-credentials` Secret;
- EndlessFS PR 17 passed pull-request PipelineRun `endlessfs-ci-xcwpj` and
  merge-queue PipelineRun `endlessfs-ci-v7wwj`, including real Chromium coverage;
- every cache-consuming task and affinity assistant used Sirius with
  `storage.xlab.now/fast-local=true`, while the shared Git and Nix PVCs and each
  per-run source PVC were Bound;
- main commit `113d739334fd6b095210b6cb91fb779439566226` completed
  `endlessfs-container-7wzsv`; its immutable `sha-113d739334fd6b095210b6cb91fb779439566226`
  and moving `edge` tags both resolved to manifest
  `sha256:ebd23aba9664c8f71c4c647bde4af673c68fe34b1bb25decb10c7b5fec7e1862`;
- the package workspace was mounted only in the trusted publishing step, not in
  Nix-store seeding, pull-request CI, or merge-queue CI.

The checked-in ruleset requires the App-owned
`tekton-xlab / endlessfs-ci-` context from GitHub App integration `949094`.
`nix run .#pipeline-policy` rejects reintroduced GitHub Actions workflows or an
Actions-only Dependabot configuration. The Darwin job remains retired and must
not be restored.
