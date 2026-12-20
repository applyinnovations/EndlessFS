# EndlessFS xlab pipelines

These Pipelines-as-Code definitions run CI and release work on the xlab
bare-metal Talos Linux cluster. They do not deploy EndlessFS and do not use the
GKE cluster that hosts `drive.endlessfs.com`.

| File | Trigger | Purpose |
| --- | --- | --- |
| `endlessfs-ci.yaml` | pull request to `main` or `gh-readonly-queue/main/*` push | Docs-only fast-skip (`scope`) + fast PR Nix checks (`nix run .#pr-tests`) |
| `endlessfs-nightly.yaml` | `incoming` webhook on `main` (23:30 AEST via `deployments` CronJob) | Full non-short `nix flake check`, headless Chromium `test-e2e`, and online `security-freshness` under `ci-nightly` PriorityClass, warming the shared Nix cache |
| `endlessfs-container.yaml` | `main` push | Publish immutable commit and `edge` OCI tags |
| `endlessfs-release.yaml` | `vMAJOR.MINOR.PATCH` tag push | Re-verify, publish release OCI tags, create the GitHub release, and upload every Nix release artifact |
| `endlessfs-darwin-smoke.disabled.yaml` | none | Deprecated, inert record for the retired Darwin smoke job |

All active runs run in xlab's `tekton-buildkit` namespace on the standard v1
Tasks only: `nix-v1` (every Nix job, in clone mode), `oci-publish-v1` (the only
registry credential) and `nix-cache-publish-v1` (the only Nix cache pusher).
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
PVC. All four active pipelines (`endlessfs-ci.yaml`, `endlessfs-nightly.yaml`,
`endlessfs-container.yaml`, and `endlessfs-release.yaml`) bind zero PVCs and
leave `nodeSelector` unset so every pod schedules on whichever worker has room.

Pull-request and merge-queue CI (`endlessfs-ci.yaml`, required status check
`tekton-xlab / endlessfs-ci-`) stays within the <= 5m warm PR budget and omits
CPU limits (`ci-velocity-policy` §2.6):

- `scope` clones commit/tree metadata (`depth: "0"`, `objectFilter: blob:none`,
  `+refs/heads/main:refs/remotes/origin/ci-base`) into a pod-local `emptyDir`
  with `basic-auth` isolated strictly to the leading central `git-clone`
  StepAction, then runs `tools/pr-scope/pr-scope.sh` in a credential-free,
  non-root, read-only step. When every changed path between the unique merge
  base with `main` and `HEAD` matches `**/*.md` or `docs/**`, `scope` emits
  `RUN_CHECKS=false` and `checks` is skipped so `tekton-xlab / endlessfs-ci-`
  still completes green without spawning a `nix-v1` pod. Mixed diffs, code
  renamed into docs, lookalike paths, and any uncertain/unavailable diff fail
  safe to `RUN_CHECKS=true`.
- `checks` (`nix-v1` in clone mode, gated on `RUN_CHECKS == "true"`) runs
  `nix run .#pr-tests -- --max-jobs 6 --cores 2` (`format`, `lint`,
  `pipeline-policy`, `repository-policy`, `release-tag-check`, `vulndb`,
  `test-imports`, offline `security`, and short Go tests
  `checks.<system>.pr-tests`; 4 CPU / 8 GiB request, 24 GiB memory limit, no
  CPU limit).

The heavier suites run overnight on `main` in `endlessfs-nightly.yaml`
(`generateName: endlessfs-nightly-`, `on-event: "[incoming]"`,
`on-target-branch: "[main]"`, `priorityClassName: ci-nightly`, triggered at
23:30 AEST by `deployments` `nightly-endlessfs-cron.yaml`):

- `checks` (`nix flake check --print-build-logs --max-jobs 6 --cores 2`: every
  static check, release/container policy check, race check, and full non-short
  Go test run) and `security-freshness` (`nix run .#security-freshness`, online
  advisory scan) run in parallel (at most 2 concurrent `ci-nightly` pods,
  matching the `ci-nightly-lanes` `ResourceQuota`);
- `e2e` (`GOMAXPROCS=8 nix run .#test-e2e`, Chromium) follows `checks`, because
  the browser tests act against wall-clock deadlines and keeping it after
  `checks` preserves the 2-pod `ci-nightly` ceiling;
- `publish-cache` in `finally` publishes the Nix closures exported via
  `CACHE_HANDOFF: "true"` to the shared Nix cache so daytime PRs stay warm.

Only code on `main` reaches the shared Nix cache: `endlessfs-nightly.yaml`
(`incoming` on `main`), `endlessfs-container.yaml` (push to `main`), and
`endlessfs-release.yaml` (version tags) publish it. `endlessfs-ci.yaml` binds
no `cache-handoff` workspace and has no `publish-cache` Task, because its
pull-request and merge-queue runs build code that is not on `main` yet. The
pipeline policy check requires this, and the xlab admission policy
`tekton-nix-cache-publish-trusted-events` denies cache publishing from
merge-queue branches.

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
staging credentials are bound in pull-request, merge-queue, or nightly CI.
`nix run .#pipeline-policy` enforces these boundaries.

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
