# Open release candidate

`rc/0.163.0` → `v0.163.0`: Remove redundant public search, typeahead, search sync workers, recent searches, and public search UI components now owned by `user-intelligence` (`#339`, Owner decision 2026-12-10).

Feature pull requests target the open release candidate, never `master`. A release candidate's first commit names its
`rc/<version>` branch and purpose here; its last commit before it merges into `master` resets this file. So on `master`, and
on a candidate that has been promoted, this reads "None"; on the open candidate (`git ls-remote --heads origin 'rc/*'`)
it names that branch. See [docs/ci.md](docs/ci.md#branches-and-releases).
