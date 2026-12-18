# Open release candidate

`rc/0.174.2`, becoming `v0.174.2`: catalog event log review leftovers: avatar progress on secondaries, purge survives a prune error, malformed events query answers 400 (contentkit#337, review #17).

Feature pull requests target the open release candidate, never `master`. A release candidate's first commit names its
`rc/<version>` branch and purpose here; its last commit before it merges into `master` resets this file. So on `master`, and
on a candidate that has been promoted, this reads "None"; on the open candidate (`git ls-remote --heads origin 'rc/*'`)
it names that branch. See [docs/ci.md](docs/ci.md#branches-and-releases).
