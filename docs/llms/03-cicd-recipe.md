# The pipeline to generate

> Build for Linux, publish the release with the asset named exactly as configured, call the webhook, then wait on the returned job until it ends — in that order. Treat HTTP 200 (`duplicate`) as success alongside 202, and gate the pipeline on the job's final `status`.

## Ordering rule

Publish the release **before** calling the webhook. The server downloads the asset the
moment it dequeues the job, which can be within a second of the call. A webhook fired
before the asset finishes uploading races the release and fails with a 404.

## GitHub Actions — complete template

This template is for an app whose provider is `github` (the default). For a `gitlab` app
use the GitLab CI pipeline in *GitLab releases* instead — the ordering rule is the same.

The architecture is already filled in for this host. The only value left to substitute is
`<ARTIFACT_NAME>` — ask the repository owner, or read it off the app's edit page.

```yaml
name: Release and deploy

on:
  push:
    tags: ['v*']

permissions:
  contents: write   # required to publish the release

jobs:
  release:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4

      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod

      - run: go test ./...

      # The output filename must equal the configured artifact name exactly:
      # no version, no SHA, no extension, and no compression.
      - name: Build binary for the deploy host
        run: |
          GOOS={{GOOS}} GOARCH={{GOARCH}} CGO_ENABLED=0 \
            go build -trimpath -ldflags "-s -w" -o <ARTIFACT_NAME> ./cmd/app

      - name: Verify the artifact contract before publishing
        run: |
          set -euo pipefail
          file <ARTIFACT_NAME> | grep -q ELF || { echo "not an ELF binary"; exit 1; }
          file <ARTIFACT_NAME> | grep -q '{{ARCH_UNAME}}' || { echo "wrong architecture for the deploy host"; exit 1; }
          size=$(stat -c%s <ARTIFACT_NAME>)
          [ "$size" -le 104857600 ] || { echo "artifact is ${size}b, over the 100MiB limit"; exit 1; }

      - name: Publish GitHub Release
        uses: softprops/action-gh-release@v2
        with:
          files: <ARTIFACT_NAME>
          fail_on_unmatched_files: true

      # Only now is the asset downloadable. The webhook answers with the job it queued
      # (or the one already running for this tag); the step then waits for that job and
      # fails the pipeline unless the deploy succeeded.
      - name: Deploy and wait for the result
        env:
          DEPLOY_URL: ${{ secrets.DEPLOY_URL }}
          DEPLOY_TOKEN: ${{ secrets.DEPLOY_TOKEN }}
        run: |
          set -euo pipefail
          code=$(curl -sS -o response.json -w '%{http_code}' -X POST "$DEPLOY_URL/webhook" \
            -H "Authorization: Bearer $DEPLOY_TOKEN" \
            -H 'Content-Type: application/json' \
            -H "Idempotency-Key: $GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT" \
            -d "{\"tag\": \"${GITHUB_REF_NAME}\"}")
          cat response.json; echo
          case "$code" in
            202) echo "deploy queued" ;;
            200) echo "already queued for this tag — waiting for that job" ;;
            503) echo "::error::deploy queue is full, retry later"; exit 1 ;;
            401) echo "::error::DEPLOY_TOKEN rejected — was it rotated in the admin UI?"; exit 1 ;;
            *)   echo "::error::webhook returned $code"; exit 1 ;;
          esac
          job=$(jq -r .jobId response.json)
          deadline=$((SECONDS + 900))
          while :; do
            [ "$SECONDS" -lt "$deadline" ] || { echo "::error::timed out waiting for job $job"; exit 1; }
            # The server holds each wait for at most ~25 s and then answers the current
            # state with X-Wait-Timeout: true; ask again until the job is terminal.
            code=$(curl -sS -o wait.json -w '%{http_code}' --max-time 60 \
                    "$DEPLOY_URL/deploy/v1/jobs/$job/wait?timeout=600" \
                    -H "Authorization: Bearer $DEPLOY_TOKEN") || { sleep 5; continue; }  # network error
            case "$code" in
              200) ;;
              429|5??) sleep 5; continue ;;   # busy or restarting: ask again
              *) echo "::error::job wait returned $code: $(cat wait.json)"; exit 1 ;;
            esac
            st=$(cat wait.json)
            [ "$(jq -r .terminal <<<"$st")" = true ] && break
          done
          echo "$st" | jq .
          [ "$(jq -r .status <<<"$st")" = succeeded ] || {
            echo "::error::deploy $(jq -r .status <<<"$st"): $(jq -r '.failureCode // "unknown"' <<<"$st")"; exit 1; }
```

## Repository secrets to create

| Secret | Value |
| --- | --- |
| `DEPLOY_URL` | Base URL of this server, without a path, e.g. `https://deploy.example.com` |
| `DEPLOY_TOKEN` | The per-application webhook secret from the admin UI (the "deploy token") |

Both are per application. One token per app keeps a leak scoped to a single deploy target.
The token is stored on the server only as a SHA-256 hash, so it cannot be recovered — if
it is lost, the owner reissues it and you update the secret. The same token authenticates
`POST /webhook` and `GET /deploy/v1/jobs/…`; it never opens the admin API.

## Non-Go projects

The contract is language-agnostic: it only asks for a self-contained Linux ELF executable.

- **Rust** — `cargo build --release --target {{RUST_TARGET}}`, then rename
  `target/{{RUST_TARGET}}/release/<bin>` to the artifact name.
- **Node/Python** — a plain interpreter script is not an ELF file and will be rejected.
  Produce a single-file executable first (`bun build --compile`, `pkg`, `pyinstaller
  --onefile`) and publish that.
- **Anything else** — if `file <asset>` does not say `ELF`, this server cannot deploy it.

## Verifying the rollout

A 202 means *accepted*, not *deployed*. The webhook body carries the job handle
(`jobId`, `statusUrl`, `waitUrl`); the template above waits on `waitUrl` with the same
deploy token and fails the pipeline unless the job ends `succeeded`. The answer names the
`failureCode` and whether the server `rolledBack`; it never contains logs — those stay in
the admin UI. See the webhook reference for the job endpoints.
