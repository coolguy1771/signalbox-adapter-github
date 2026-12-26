# signalbox-adapter-github

Starts, finds and stops GitHub Actions runs, and resolves refs. Configuration is in
the README of `signalbox-sdk`. The credential file holds a token, and the instance's
base URL is `https://api.github.com`.

## Prepare a workflow

The workflow must declare the input and use it in `run-name`. The title is the only
place where the API shows it. The adapter reads the workflow file first and refuses
to dispatch it if the title does not contain the input.

```yaml
run-name: Build [${{ inputs.signalbox_correlation_id }}]
on:
  workflow_dispatch:
    inputs:
      signalbox_correlation_id: {type: string}
```

Permissions: `actions: write`, `contents: read`.

## Limits

- A lookup reads the last 1000 dispatched runs of the workflow, which is as far as
  GitHub goes. If all are taken and none match, the operation goes to `NEEDS_OPERATOR`.
- Core drops links to `github.com`, because the instance's host is `api.github.com`.
- Native IDs contain the repository name, so a renamed repository needs a new mapping.
- Discovery and logs are not implemented.

## Release

Push a tag such as `v0.1.0`. The tag must match
`version` in the manifest. GoReleaser publishes archives and images with checksums, a signature, SBOMs
and provenance. A release fails while `go.mod` still replaces a module with a local
directory. `make snapshot` builds everything locally without publishing.
