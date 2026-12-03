# Open release candidate

`rc/0.148.0` is the next release: OpenRails 0.288's hand-written Go client in `adapters/openrails`, Go 1.27.4 and AuthKit 1.65 in every module, and the 2026-12-02 legacy-code deletions.

Feature pull requests target the open release candidate, never `master`. A release candidate's first commit names its
`rc/<version>` branch and purpose here; its last commit before it merges into `master` resets this file. So on `master`, and
on a candidate that has been promoted, this reads "None"; on the open candidate (`git ls-remote --heads origin 'rc/*'`)
it names that branch. See [docs/ci.md](docs/ci.md#branches-and-releases).
