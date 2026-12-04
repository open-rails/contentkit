# Open release candidate

`rc/0.150.0` is the next release: the critical suite in twelve parallel shards, so a full run takes 6 to 11 minutes instead of about 53, and a release racing a version's first one no longer marks it updated.

Feature pull requests target the open release candidate, never `master`. A release candidate's first commit names its
`rc/<version>` branch and purpose here; its last commit before it merges into `master` resets this file. So on `master`, and
on a candidate that has been promoted, this reads "None"; on the open candidate (`git ls-remote --heads origin 'rc/*'`)
it names that branch. See [docs/ci.md](docs/ci.md#branches-and-releases).
