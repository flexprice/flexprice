# flexprice-ui

Builds one commit of a Flexprice UI and syncs it to S3 or GCS as a
post-install/post-upgrade hook Job. Touches no backend objects.

## Values

| Key | Default | Notes |
|---|---|---|
| `source` | `portal` | `front` (public, npm) or `portal` (private, pnpm) |
| `ref` | required | 40-char commit sha |
| `repoUrl`, `installCommand`, `buildCommand`, `distDir`, `image` | preset | override the source preset |
| `buildEnv` | `{}` | `VITE_*` values baked into the bundle |
| `gitToken.existingSecret`, `gitToken.key` | `""`, `token` | read-only token; required for `portal` |
| `cloud` | `aws` | `aws` or `gcp` |
| `bucket` | required | target bucket |
| `awsRegion` | required on aws | |
| `tokenAudience` | `""` | gcp only, `<project>.svc.id.goog` |
| `serviceAccount.create`, `.name`, `.annotations` | `true`, `""`, `{}` | IRSA or Workload Identity binding |
| `prune` | `false` | delete bucket objects missing from the build; keeps old chunks for open tabs by default |
| `gzip` | `true` | gzip text assets at rest, served with `Content-Encoding: gzip`; `index.html`, `meta.json`, `build-info.json` stay plain |
| `asHook` | `true` | `false` renders a plain Job |
| `maxOldSpaceMb` | `6144` | keep below the memory limit |
| `resources`, `syncResources`, `nodeSelector`, `tolerations` | | passthrough |

## Example: portal on AWS

```yaml
source: portal
ref: 0123456789abcdef0123456789abcdef01234567
bucket: example-ui-bucket
awsRegion: us-east-1
gitToken:
  existingSecret: portal-git-token
buildEnv:
  VITE_API_URL: https://api.example.com
serviceAccount:
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::111122223333:role/ui-sync
```

## Operate

- Deploy: commit a new `ref`, sync.
- Auto-sync works because the `<fullname>-build` ConfigMap changes with `ref`.
- Rebuild: sync again.
- A failed hook Job stays `ttlSecondsAfterFinished` (default 1h) for logs, then retry by Sync. To retry the same inputs sooner, `kubectl delete job <name>` first.
- With `asHook: false` there is no TTL: delete a failed Job before retrying the same inputs.
- Rollback: set `ref` to the previous sha, sync.
- Workload Identity is pod-wide on GCP: scope the GSA to this bucket only. Same for the IRSA role on AWS.
