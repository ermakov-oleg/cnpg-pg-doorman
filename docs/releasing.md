# Releasing

Every push to `main` runs the CI workflow. Only when it passes, release-please updates the release PR or, after that PR is merged, creates the tag and the GitHub Release. The release workflow then checks again that CI passed for the tagged commit and publishes the images, `manifest.yaml` and the chart.

CI consists of lint, unit tests, chart checks, the e2e suite, a chart install in kind, a build of the release images without publishing, and the vulnerability scan.

## Supported versions

The [Supported Versions](../.github/workflows/supported-versions.yml) workflow runs the e2e suite every Monday against the minimum versions from the README and against the current ones from `Taskfile.yml`. A third run uses PostgreSQL 19, because the tests otherwise run on PostgreSQL 18. It also repeats the vulnerability scan. When a weekly run fails, it opens an issue that is assigned to the repository owner. Start it manually before a release that changes the minimum versions, or with inputs to test another combination.

When CloudNativePG drops a Kubernetes version, raise the minimum in the README, in `kubeVersion` of the chart and in the workflow together.

## Vulnerabilities

`task scan` checks what is shipped: `govulncheck` reads the plugin and wrapper binaries, Trivy reads both images. The scan runs in every PR, on `main` and weekly.

It fails, and so blocks a release, on:

- a known vulnerability in Go code that the binaries contain;
- a HIGH or CRITICAL vulnerability in an image for which a fixed version exists.

Fix it by updating the dependency or the base image. If that is not possible yet, and the vulnerable code is not reachable in the plugin or the sidecar, add the CVE to `.trivyignore.yaml` with a `statement` and an `expired_at` date at most 30 days ahead. An entry that expires blocks the release again. `govulncheck` findings cannot be ignored.
