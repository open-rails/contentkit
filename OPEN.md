# Open release candidate

`rc/0.164.0`: Discovery query performance (kind-less `content_facets` published/oldest indexes, deduplicated visibility predicates) and optional read-replica Postgres pool (`Deps.PostgresRead`) (open-rails/tracker contentkit #341).

Feature pull requests target the open release candidate, never `master`. A release candidate's first commit names its
`rc/<version>` branch and purpose here; its last commit before it merges into `master` resets this file. So on `master`, and
on a candidate that has been promoted, this reads "None"; on the open candidate (`git ls-remote --heads origin 'rc/*'`)
it names that branch. See [docs/ci.md](docs/ci.md#branches-and-releases).
