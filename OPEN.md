# Open release candidate

`rc/0.162.0` → `v0.162.0`: Host catalog export cursor (`ExportCatalogPage`) & `ViewerVisibility` policy projection for `user-intelligence v0.11.0` discovery sync and signed query-token `forced_filters` (`#338`, Owner decision 2026-12-10).

Feature pull requests target the open release candidate, never `master`. A release candidate's first commit names its
`rc/<version>` branch and purpose here; its last commit before it merges into `master` resets this file. So on `master`, and
on a candidate that has been promoted, this reads "None"; on the open candidate (`git ls-remote --heads origin 'rc/*'`)
it names that branch. See [docs/ci.md](docs/ci.md#branches-and-releases).
