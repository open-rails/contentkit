# Open release candidate

`rc/0.149.0` is the next release: catalog input limits, 400 and 404 in place of 500s for bad input, channel restore under a purge claim, and version-purge receipt cleanup.

Feature pull requests target the open release candidate, never `master`. A release candidate's first commit names its
`rc/<version>` branch and purpose here; its last commit before it merges into `master` resets this file. So on `master`, and
on a candidate that has been promoted, this reads "None"; on the open candidate (`git ls-remote --heads origin 'rc/*'`)
it names that branch. See [docs/ci.md](docs/ci.md#branches-and-releases).
