# GitLab releases (provider = gitlab)

> An app can be deployed from a GitLab release instead of a GitHub one: the owner sets the app's provider to `gitlab` and its repo path to the GitLab project path. The artifact contract is unchanged — raw Linux ELF, exact asset name, at most 100 MiB — but the asset is a release *link*, resolved through the GitLab Releases API, whose `name` must equal the configured artifact name byte for byte.

## The provider switch

Every app has a provider, configured in the admin UI next to the repo field:

| Provider | Repo path | How the download URL is found |
| --- | --- | --- |
| `github` (default; every app created before this feature) | `owner/repo` | `https://github.com/{repo}/releases/download/{tag}/{artifact}`, or the GitHub API asset URL when the server holds a GitHub token |
| `gitlab` | project path, nested groups allowed: `group/project`, `group/subgroup/project` | GitLab Releases API, see below |

Ask the repository owner which provider the app uses. Nothing in the webhook call changes:
the pipeline still sends `POST /webhook` with the per-app bearer token and `{"tag": "..."}`.

## How the server resolves a GitLab asset

There is no URL pattern for GitLab. On every deploy the server calls

```
GET {GITLAB_BASE_URL}/api/v4/projects/{url-encoded project path}/releases/{url-encoded tag}
```

and picks the entry of `assets.links[]` whose `name` equals the configured artifact name
**byte for byte** (only if no name matches, a link whose URL ends in `/<artifact name>` is
accepted). It then downloads that link's `direct_asset_url` (falling back to its `url`).

- No release for the tag, or no link with that name → the deploy fails with
  `gitlab: release <tag> has no asset named <artifact>` (or a 404 status). The webhook
  already returned 202, so your pipeline is green while the rollout dies: wait for the job
  (`/deploy/v1/jobs/{jobId}/wait`), whose `failureCode` is `artifact_not_found`. A release that
  exists but whose link is not added yet makes a webhook deploy wait for it (`ARTIFACT_WAIT_SEC`),
  as for GitHub. A GitLab 401/403 is reported as `download_failed` with a message naming GitLab
  (`github_auth` is only for the GitHub token).
- `autodeploy_preflight` / `POST /apps/{id}/deploy?dryRun=true` checks a GitLab release on
  GitLab: the link, its size (from a ranged read, GitLab gives none) and the ELF header; the
  digest check is a remark, never a failure. A server that cannot look up the app's provider
  answers `release_exists` with `provider_unsupported` instead of asking GitHub.
- The link's display name is what matters, not the uploaded file name. Name the link
  exactly the configured artifact name.
- GitLab publishes no checksum for release links, so a GitLab deploy is never
  digest-verified; the app's "require digest" setting must be off (the admin UI enforces it).
- Private projects: the server sends its own GitLab token (`PRIVATE-TOKEN`, scope
  `read_api`), configured by the owner on the admin UI's GitLab page or via `GITLAB_TOKEN`.
  The token is only sent to the GitLab instance itself, never to another host a link points
  at or redirects to. Your pipeline does not need to provide it.

## GitLab CI — minimum pipeline

Builds an arm64 ELF (change `GOARCH` to the value in *This host*), uploads it to the
project's generic package registry, creates the release with a link named exactly the
artifact name, and only then calls the webhook. Substitute `<ARTIFACT_NAME>`; store the
per-app deploy token as a masked CI/CD variable `DEPLOY_TOKEN` and the server URL as
`DEPLOY_URL`.

```yaml
stages: [build, release, deploy]

variables:
  ARTIFACT_NAME: "<ARTIFACT_NAME>"   # the configured artifact name, byte for byte
  PACKAGE_NAME: "app"

build:
  stage: build
  image: golang:latest
  rules:
    - if: $CI_COMMIT_TAG
  script:
    # Raw ELF, no archive, no version in the file name.
    - GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$ARTIFACT_NAME" ./cmd/app
  artifacts:
    paths: ["$ARTIFACT_NAME"]

release:
  stage: release
  image: curlimages/curl:latest
  rules:
    - if: $CI_COMMIT_TAG
  script:
    - PKG_URL="${CI_API_V4_URL}/projects/${CI_PROJECT_ID}/packages/generic/${PACKAGE_NAME}/${CI_COMMIT_TAG}/${ARTIFACT_NAME}"
    # 1. Upload the binary as a generic package file (the API method is PUT).
    - 'curl --fail-with-body --header "JOB-TOKEN: ${CI_JOB_TOKEN}" --upload-file "$ARTIFACT_NAME" "$PKG_URL"'
    # 2. Create the release; the link name MUST equal the artifact name.
    - >
      curl --fail-with-body --request POST
      --header "JOB-TOKEN: ${CI_JOB_TOKEN}" --header "Content-Type: application/json"
      --data "{\"tag_name\": \"${CI_COMMIT_TAG}\", \"name\": \"${CI_COMMIT_TAG}\",
      \"assets\": {\"links\": [{\"name\": \"${ARTIFACT_NAME}\", \"url\": \"${PKG_URL}\", \"link_type\": \"package\"}]}}"
      "${CI_API_V4_URL}/projects/${CI_PROJECT_ID}/releases"

deploy:
  stage: deploy
  image: curlimages/curl:latest
  rules:
    - if: $CI_COMMIT_TAG
  script:
    # 3. Only after the release exists: tell auto-deploy which tag to roll out.
    #    202 = queued, 200 = this tag is already queued or running; both are success.
    - >
      code=$(curl --silent --output /dev/stderr --write-out "%{http_code}"
      --request POST "${DEPLOY_URL}/webhook"
      --header "Authorization: Bearer ${DEPLOY_TOKEN}" --header "Content-Type: application/json"
      --data "{\"tag\": \"${CI_COMMIT_TAG}\"}");
      [ "$code" = "202" ] || [ "$code" = "200" ]
```

Equivalent API calls, for reference:

1. `PUT /projects/:id/packages/generic/<pkg>/<tag>/<artifact>` — the raw ELF.
2. `POST /projects/:id/releases` with
   `assets.links = [{"name": "<artifact>", "url": "<the package URL from step 1>", "link_type": "package"}]`.
3. `POST {server}/webhook` with `{"tag": "<tag>"}` and `Authorization: Bearer <per-app token>`.

The `JOB-TOKEN` works for steps 1 and 2 inside GitLab CI. A project that is private needs
nothing else from the pipeline — the server reads the release and the package with its own
GitLab token.
