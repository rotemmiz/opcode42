# Colima fallback for GitHub Actions

Opcode42 uses GitHub-hosted runners by default. Set `OPCODE42_CI_RUNNER=colima` to route `codegen-fresh`, `android`, and `spec-drift` to an ephemeral Ubuntu 24.04 x64 runner under Rosetta. `build-test-lint` and `self-diff` require Docker. The packaged full-install comparison in `goreleaser-snapshot` requires native Linux x86-64. These jobs use GitHub-hosted runners. Fork PRs, Android emulator E2E, and tagged releases also use GitHub-hosted runners.

## Prepare the runner

Use an Apple Silicon Mac with Colima, Docker CLI, Rosetta, and `gh` signed in as a repository administrator. In [Settings → Actions → General](https://github.com/rotemmiz/opcode42/settings/actions), select **Require approval for all external contributors**. Opcode42 is public, so the launcher verifies this setting before each registration. Keep fork runs pending approval while the runner is online, since a fork can change its workflow to request the runner directly. [GitHub's guidance for self-hosted runners](https://docs.github.com/en/actions/reference/security/secure-use#hardening-for-self-hosted-runners)

```sh
colima start opcode42-ci --runtime docker --cpus 8 --memory 16 --disk 40 \
  --mount none --vm-type vz --vz-rosetta --ssh-agent=false --ssh-config=false --activate=false
bash scripts/ci-runner/runner.sh build
caffeinate -i bash scripts/ci-runner/runner.sh serve
```

This starts a dedicated VM and listens for jobs on `opcode42-colima-x64`. Use `run` in place of `serve` to take a single job. Each job gets a fresh non-root container. The VM has no Mac mounts or forwarded SSH agent, and the container has no Docker socket, forwarded GitHub CLI credentials, or shared cache. The workflows install the same toolchains as hosted CI and disable Actions dependency caching on Colima.

Once `ci-runner-smoke.yml` is on the default branch, run **Colima runner smoke** from the Actions tab to verify checkout, Ubuntu x64, and the runner environment. The smoke job can run while `OPCODE42_CI_RUNNER` is unset.

## Route checks to Colima

With `serve` running, set the variable and trigger fresh CI and conformance runs on a branch in `rotemmiz/opcode42` that includes the selectors. Push to an open same-repository PR to get its usual checks, or dispatch `ci` and `conformance` manually once they are available on the default branch. A complete CI run still needs hosted capacity for the Docker-dependent jobs.

```sh
gh variable set OPCODE42_CI_RUNNER --repo rotemmiz/opcode42 --body colima
gh pr checks --watch
```

When hosted capacity returns, delete the variable before starting a new run. After the last Colima job finishes, press `Ctrl+C` in the runner terminal and stop the VM. The launcher removes the container and any remaining runner registration on exit.

```sh
gh variable delete OPCODE42_CI_RUNNER --repo rotemmiz/opcode42
colima stop opcode42-ci
```
