#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
docker_cli=(docker --context colima-opcode42-ci)
image=opcode42-ci-runner:ubuntu-24.04
repository=rotemmiz/opcode42
label=opcode42-colima-x64

case "${1:-}" in
  build)
    "${docker_cli[@]}" build --pull --platform linux/amd64 --tag "$image" "$script_dir"
    ;;
  serve)
    while bash "$script_dir/runner.sh" run; do :; done
    exit 1
    ;;
  run)
    # A fork can change runs-on in its own PR workflow. Check the GitHub policy
    # before each registration, since workflow conditions alone cannot stop it.
    approval_policy=$(gh api "repos/$repository/actions/permissions/fork-pr-contributor-approval" \
      --jq .approval_policy)
    if [[ "$approval_policy" != all_external_contributors ]]; then
      printf 'Set Actions to require approval for all external contributors before starting this runner.\n' >&2
      exit 1
    fi

    "${docker_cli[@]}" image inspect "$image" >/dev/null
    runner_name="opcode42-colima-$(date +%s)-$$"

    cleanup() {
      "${docker_cli[@]}" rm -f "$runner_name" >/dev/null 2>&1 || true
      local runner_id
      runner_id=$(gh api --paginate "repos/$repository/actions/runners" \
        --jq ".runners[] | select(.name == \"$runner_name\") | .id") || {
        printf 'Could not check GitHub for runner %s.\n' "$runner_name" >&2
        return 0
      }
      if [[ "$runner_id" =~ ^[0-9]+$ ]]; then
        gh api --method DELETE "repos/$repository/actions/runners/$runner_id" --silent ||
          printf 'Could not remove runner %s (%s) from GitHub.\n' "$runner_name" "$runner_id" >&2
      fi
    }

    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM

    # shellcheck disable=SC2016 # Expand runner arguments inside the container.
    gh api --method POST "repos/$repository/actions/runners/registration-token" --jq .token |
      "${docker_cli[@]}" run --rm --init --interactive --pull=never --platform linux/amd64 \
        --cap-drop=ALL --security-opt no-new-privileges --name "$runner_name" "$image" bash -euc '
          IFS= read -r token
          test -n "$token"
          ./config.sh --unattended --ephemeral --no-default-labels \
            --url "$1" --name "$2" --labels "$3" --token "$token"
          unset token
          exec ./run.sh
        ' bash "https://github.com/$repository" "$runner_name" "$label"
    ;;
  *)
    echo "Usage: bash scripts/ci-runner/runner.sh {build|run|serve}" >&2
    exit 2
    ;;
esac
