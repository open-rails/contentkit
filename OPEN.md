# Open release candidate

`rc/0.151.0` is the next release: linear event-log flush for large tag merges and deletes, member downloads that keep working while billing reads fail, a timeout on the standalone server's OpenRails client, one billing read per request during an outage, and 400s for bad library input.

Feature pull requests target the open release candidate, never `master`. A release candidate's first commit names its
`rc/<version>` branch and purpose here; its last commit before it merges into `master` resets this file. So on `master`, and
on a candidate that has been promoted, this reads "None"; on the open candidate (`git ls-remote --heads origin 'rc/*'`)
it names that branch. See [docs/ci.md](docs/ci.md#branches-and-releases).
