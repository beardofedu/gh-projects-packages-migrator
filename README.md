# GitHub Projects & Packages Migrator

A Go-based `gh` extension for copying **Projects v2** and **GitHub Packages**
between GitHub Enterprise Cloud, GitHub Enterprise Cloud with data residency
(`*.ghe.com`), and GitHub Enterprise Server.

**Copy, verify, then cut over.** The tool never deletes source data. Imports and
package migrations are dry runs unless you explicitly add `--apply`. This is not
a full enterprise migration tool: repositories, issues, pull requests, identities,
and enterprise settings must be migrated separately.

📖 **Step-by-step usage guide:** <https://beardofedu.github.io/gh-projects-packages-migrator/>
(source in [`docs/`](docs/), styled with [Primer CSS](https://primer.style/) and deployed by
the Pages workflow on pushes to `main` after an automated WCAG 2.2 AA check passes).

## Install

Requires [GitHub CLI](https://cli.github.com/) and Go 1.23 or newer when building
from source:

```sh
git clone https://github.com/beardofedu/gh-projects-packages-migrator.git
cd gh-projects-packages-migrator
go build -o gh-projects-packages-migrator .
gh extension install .
gh projects-packages-migrator --help
```

Once a maintainer publishes a versioned release, precompiled installation is:

```sh
gh extension install beardofedu/gh-projects-packages-migrator
```

The release workflow builds extension binaries with the current stable Go
toolchain on `v*` tags. Until the first
release is published, use the source installation above. You can also run the
binary directly, or use `go run .`.

## Authentication and host configuration

Provide separate source and target tokens through environment variables. Do not
put tokens on the command line, in mapping files, or in your shell history:

```sh
# Populate these using your secret manager or a secure interactive prompt.
export GH_SOURCE_TOKEN
export GH_TARGET_TOKEN
```

`--source-token-env NAME` and `--target-token-env NAME` select alternative
environment variables. When a variable is empty, the tool uses
`gh auth token --hostname HOST` for that endpoint. Configure each host with
`gh auth login --hostname HOST` first if using this fallback. The extension does
not add scopes to existing credentials.

| Purpose | Typical classic PAT permissions |
| --- | --- |
| Read Projects v2 | `read:project`, plus visibility into referenced repositories |
| Create/update Projects v2 | `project`, plus access to target organizations, users, and referenced repositories |
| Read packages | `read:packages`, plus access to the package and its backing private repository where applicable |
| Publish packages | `write:packages`, plus repository/organization permissions required by that registry |

Use the authentication type supported by each GitHub product and registry.
GitHub Packages commonly requires a **personal access token (classic)**; a
fine-grained token is not a universal substitute. Authorize tokens for SAML SSO
where required. Enterprise, IP allow-list, organization, and registry policies
still apply.

Every source/target command accepts the corresponding flags:

| Flag | Default / behavior |
| --- | --- |
| `--source-host`, `--target-host` | `github.com` |
| `--source-api-url`, `--target-api-url` | Explicit REST API root override |
| `--source-owner`, `--target-owner` | Required organization or user login, not enterprise slug |
| `--source-token-env`, `--target-token-env` | `GH_SOURCE_TOKEN`, `GH_TARGET_TOKEN` |

Automatic endpoint selection:

| Host | REST | GraphQL |
| --- | --- | --- |
| `github.com` | `https://api.github.com` | `https://api.github.com/graphql` |
| `acme.ghe.com` | `https://api.acme.ghe.com` | `https://api.acme.ghe.com/graphql` |
| `github.internal.example` | `https://github.internal.example/api/v3` | `https://github.internal.example/api/graphql` |

An API override ending in `/api/v3` maps to `/api/graphql`; other API roots map
to `/graphql`. Set both the host (for `gh` authentication) and the API override
when using a custom topology. APIs must use HTTPS; HTTP is allowed only on
loopback for local testing. TLS certificate verification is never disabled:
configure your operating system's trust store for private enterprise CAs.

## Projects v2

Projects belong to an **organization or user**, not to an enterprise directly.
Select one project by its owner and project number (the number in its web URL).
Repeat the command for additional projects/owners. Projects (classic) are not
supported.

### Export a project

```sh
gh projects-packages-migrator projects export \
  --source-host github.internal.example \
  --source-owner old-org \
  --project 7 \
  --output project-7.json
```

The versioned JSON archive includes project title, description, README, closed
state, field definitions, item content references, draft titles/bodies/assignees,
custom field values, and archived item state. Fields, items, and item field values
are paginated. Archives are created with owner-only permissions on POSIX and
**never overwrite an existing file**. On Windows, secure the containing directory
with appropriate ACLs. Treat archives as sensitive: they contain private issue
bodies, draft content, user logins, and repository URLs. Do not commit them.

### Map destination issues, pull requests, and users

Migrate repositories and issues/PRs with your repository migration process first.
Create a mapping JSON file:

```json
{
  "items": {
    "https://github.internal.example/old-org/app/issues/12": "new-org/app#35",
    "https://github.internal.example/old-org/app/pull/18": "new-org/app#41"
  },
  "users": {
    "old-login": "new-login"
  }
}
```

Keys are exact source issue/PR URLs from the archive. Values are target
`owner/repository#number` references on the target host. **Every linked issue or
PR requires an explicit mapping**, even when names/numbers happen to match;
repository migrations do not necessarily preserve numbers. An issue cannot map
to a PR or vice versa, and multiple source items cannot map to one target item.
The `users` map applies to draft assignees; every assigned source login needs a
mapping, including unchanged logins. Target issues/PRs keep their existing target
assignees and repository-backed metadata.

### Preflight, then import

```sh
# Read-only: validate the archive and resolve target references.
gh projects-packages-migrator projects import \
  --input project-7.json \
  --target-host acme.ghe.com \
  --target-owner new-org \
  --mapping mapping.json

# After reviewing the plan, repeat with --apply.
gh projects-packages-migrator projects import \
  --input project-7.json \
  --target-host acme.ghe.com \
  --target-owner new-org \
  --mapping mapping.json \
  --apply
```

Use `--source-owner-type user` / `--target-owner-type user` for user-owned
projects; the default is `organization`. The target project is **always private**
to avoid unintentionally exposing data. Configure visibility and access after
verification.

For a direct in-memory copy, use `projects migrate` with `--source-*`,
`--target-*`, `--project`, and `--mapping`:

```sh
gh projects-packages-migrator projects migrate \
  --source-host github.internal.example --source-owner old-org --project 7 \
  --target-host github.com --target-owner new-org \
  --mapping mapping.json
```

This is also a dry run unless `--apply` is present. Use export/import when you need
an inspectable snapshot or separate source and target access windows.

### What Projects migration preserves

| Data | Behavior |
| --- | --- |
| Title, short description, README | Copied |
| Closed project / archived items | Restored after creating content |
| Custom text, number, date fields and values | Recreated, including zero/empty text values |
| Single-select fields, options, colors, descriptions, values | Recreated; IDs remapped, including the default Status field |
| Draft issues | New draft with title/body and explicitly mapped assignees |
| Linked issues and PRs | Links to explicitly mapped, already-existing target content |
| Built-in repository-backed fields | Read from the linked destination issue/PR; not migrated independently |
| Iteration, organization issue fields, and other unsupported custom field types | Warned and omitted; import requires `--allow-lossy` |
| Redacted/inaccessible item content | Warned and omitted; import requires `--allow-lossy` |
| Views, layouts, filters, sort/group settings, charts, workflows, auto-add rules | Not copied |
| Collaborators, teams, access grants, linked repositories, templates | Not copied |
| Item order, activity/history, authorship, timestamps, source IDs/URLs | Not preserved |
| Issue/PR bodies, labels, milestones, assignees, relationships, attachments | Not migrated; existing target issue/PR content is authoritative |

The tool prints the baseline exclusions before every import. Data-specific
warnings require explicit `--allow-lossy`; this flag does not bypass invalid
mappings or malformed archives. An export refuses drafts with more than 100
assignees rather than truncating them.

If a supported source field named `Status` has a different type, import renames
the target's generated Status field to a non-conflicting name before recreating
the source field and its values.

## GitHub Packages

Package migration uses **organization-owned** package inventory. Run once per
source/target organization and package ecosystem. It downloads/copies and
republishes versions; GitHub's REST Packages API does not provide a universal
cross-enterprise "transfer package" operation.

```sh
# Inspect a selected package without publishing.
gh projects-packages-migrator packages migrate \
  --source-host github.com --source-owner old-org \
  --target-host acme.ghe.com --target-owner new-org \
  --target-registry 'https://containers.acme.ghe.com/{owner}' \
  --types container --names my-image

# After reviewing its plan and registry configuration, add --apply to publish.
```

`--types` accepts comma-separated `container,npm,maven,nuget,rubygems`.
`--names` filters exact REST package names; omitted names select all packages of
the chosen types. Start with one package/version family rather than an entire
organization. Do not select unrelated packages or an untrusted destination.

For container copies, install [`skopeo`](https://github.com/containers/skopeo)
and make it available on `PATH`. Other ecosystems use native HTTP and do not
require npm, Java/Maven, .NET, or gem to publish. npm package scripts are never
executed.

Non-GitHub.com API endpoints require explicit `--source-registry` /
`--target-registry` URLs; the tool deliberately does not guess enterprise registry
topology. Ask your enterprise administrator for the enabled registry endpoints.
For GHE.com containers, the documented registry host is
`containers.SUBDOMAIN.ghe.com`; include `/{owner}` in this tool's registry URL.
GHES registry support and subdomain
configuration depend on the server version.

`--source-username` and `--target-username` accept the **token owner's user
login**, not the organization name. If omitted, each login is resolved with that
endpoint's authenticated `GET /user`. This requires a user token; supply the
appropriate username explicitly if your supported credential type cannot call
that endpoint. Managed-user logins containing an underscore are supported.

### Registry URL forms

These are the inferred defaults **only for the GitHub.com REST API**:

| Type | Registry URL |
| --- | --- |
| container | `https://ghcr.io/{owner}` |
| npm | `https://npm.pkg.github.com` |
| maven | `https://maven.pkg.github.com/{owner}/{repository}` |
| nuget | `https://nuget.pkg.github.com/{owner}/index.json` |
| rubygems | `https://rubygems.pkg.github.com/{owner}` |

Inferred registry URLs lowercase the owner namespace without changing the API
login. Explicit overrides preserve the configured casing.

Overrides accept `{owner}`, `{repository}`, and `{type}` placeholders.
`{owner}` is the configured source or target organization. `{repository}` is the
**source package's linked repository name**, reused under the target owner;
missing repository linkage is an error when this placeholder is used. Use a
literal target repository path when intentionally changing repository names.
`{type}` is the selected package type.

The override applies to **every selected type**, so normally use one `--types`
value per run when supplying registry overrides. Containers require a URL that
includes the namespace (the package name is appended); npm requires a registry
root; Maven requires an owner/repository URL before the group/artifact path.
NuGet requires a **v3 service index**, not a v2 feed or package upload URL:
source `PackageBaseAddress` and target `PackagePublish` resources must be
advertised on the same origin as their service index.

### Package fidelity and prerequisites

| Type | Copied | Important limits |
| --- | --- | --- |
| Container | All inventoried version digests, tags, untagged digests, and multi-platform manifests via `skopeo --all --preserve-digests` | Requires `skopeo`; signatures, OCI referrers, and attestations are not enumerated/copied as attachments |
| npm | All inventoried versions, tarballs, and dist-tags | Top-level `@source-owner/name` becomes `@target-owner/name`; tarballs and integrity metadata change; `publishConfig` is removed; dependencies, embedded URLs, provenance, and signatures are not migrated/rewritten |
| Maven | Release POMs, supported primary archive, standard sources/javadoc JARs when present, merged version metadata, regenerated MD5/SHA-1/SHA-256 sidecars | Requires `--allow-incomplete`; no arbitrary classifiers, signatures, SHA-512 sidecars, or snapshots |
| NuGet | Original `.nupkg` bytes for all inventoried versions, with normalized version lookup | Requires `--allow-incomplete`; symbols and listing/unlisted state are not preserved; repository metadata inside archives stays unchanged |
| RubyGems | Original `.gem` bytes for all discovered version/platform variants | Source must support the compact index `/info/{name}`, or the optional versions JSON API fallback; target must support `POST /api/v1/gems`; unsupported discovery fails before publishing |

Maven supports JARs (including `maven-plugin` and `bundle`), POM-only packages,
WAR, EAR, AAR, and ZIP packaging. Non-POM primary artifacts must be ZIP-based.
Coordinates are verified against the POM, including dotted artifact IDs.
SNAPSHOT/timestamped snapshot versions and unresolved property-based coordinates
are rejected, not converted. Metadata merges destination version names and
preserves existing `latest`/`release` values; unknown metadata fields are not
retained. Optional standard sources/javadoc 404s are treated as absent.

`--allow-incomplete` is required when applying a nonempty Maven or NuGet
inventory, after reviewing the limitations above. It is not required for dry
runs and does not permit snapshots, malformed packages, or missing artifacts.
Native HTTP artifacts are prepared before publishing; preparation failures stop
the migration. RubyGems checks advertised compact-index SHA-256 digests when
available. Its compact-index and optional JSON discovery are protocol-tested,
but live interoperability depends on the registry implementation.

**Package dry run is inventory-only:** it enumerates packages/versions and plans
locations, but does not download artifacts, invoke skopeo, check target
collisions, or prove registry compatibility. Apply performs artifact validation.
Identical expanded source/target locations are rejected (npm allows one registry
with different owner scopes).

**There is no skip-existing or no-overwrite guarantee.** Registry conflicts
fail visibly; accepted writes are retained. Container tags and npm dist-tags can
replace existing destination mappings, and Maven PUTs can overwrite artifacts
where permitted. Use a new destination namespace/repository when possible and
back up existing target state before `--apply`. Earlier writes are not rolled
back.

Package IDs, download statistics, original publishers, creation timestamps,
visibility, access grants, provenance, repository associations, and upstream
client configuration are not transferable as a universal package archive.
Repository-scoped registries require appropriate target repositories and
permissions. Packages are published with destination registry behavior; do not
assume source visibility or inherited access is preserved. Independently verify
and configure target access before cutover.

## Operational safety and recovery

- **No delete operations.** "Move" means copy followed by your independently
  verified cutover. Source cleanup is outside this tool.
- **Not transactional or resumable.** An API, registry, permission, or network
  error can leave partial target data. The command exits nonzero and stops rather
  than silently skipping failed work. Keep the output and inspect the target.
- **Projects are always new.** Rerunning `--apply` creates another project.
  The new project's URL/ID is printed immediately, before further writes. Remove
  or reconcile partial target projects manually before retrying. If writing the
  recovery details fails, import stops and includes the URL/ID in the error.
- **No blind write retries.** Project mutations are never retried, including
  after a lost response. Read-only GraphQL requests have bounded rate-limit
  retries (up to two retries, at most 60 seconds per wait); longer limits require
  a later rerun.
- **Package rate limits fail immediately.** Native package HTTP uses no
  application-level backoff/retry for 403/429 or uploads; retry only after
  inspecting partial target state. Requests have a ten-minute timeout; download
  redirects are bounded and do not forward credentials across origins. API
  redirects are rejected. Skopeo's own transport behavior is managed by skopeo.
- **Dry run is preflight, not a guarantee.** It checks readable identities and
  references, but cannot prove that write permissions, policies, storage quotas,
  or all server-version-specific mutations will succeed.
- **Version-dependent APIs.** Projects v2 and each package registry must be
  enabled and supported on both hosts. Older GHES releases may lack queried
  fields or required mutations; API errors are surfaced, not silently downgraded.
  Project export requires the `items(archivedStates:)` argument and the
  `ProjectV2FieldCommon.isIssueField` field so archived items and unsupported
  organization issue fields are not silently mishandled.
- **Credential handling.** Tokens are supplied through environment/`gh`, never
  command-line token flags. The GraphQL client does not follow redirects and
  redacts its token from API error messages. Review local files and output before
  sharing them. Package staging directories contain a local `.gitignore` that
  excludes all their contents before artifacts or credential authfiles are
  written; normal cleanup removes the directory on return. Do not force-add
  staging files, and remove any directory left after forced termination.

Before cutover, compare source/target project item counts, field values, draft
assignments, archived states, and issue/PR links. Verify package versions,
digests/artifacts, tags, visibility, and downstream installation using a
representative consumer. Configure target access, workflows, and repository links
manually, then update clients to use the destination.

## Development

```sh
go test -race ./...
go vet ./...
go build .
```

To check the documentation site's accessibility locally (needs Node.js and Chrome):

```sh
cd .github/a11y
npm ci --ignore-scripts
CHROME_PATH="/path/to/chrome" npm run check
```

Tests use local HTTP servers and fake command runners; they do not require live
enterprise credentials or migrate real customer data. CI runs on Linux, macOS,
and Windows. Live cross-enterprise behavior depends on your GitHub versions,
registry configuration, and enterprise policies; test a small private migration
first.

## API references

- [Using the API to manage Projects](https://docs.github.com/en/issues/planning-and-tracking-with-projects/automating-your-project/using-the-api-to-manage-projects)
- [GraphQL Projects reference](https://docs.github.com/en/graphql/reference/projects)
- [GitHub Packages REST API](https://docs.github.com/en/rest/packages/packages)
- [Working with GitHub Packages registries](https://docs.github.com/en/packages/working-with-a-github-packages-registry)
- [GitHub Enterprise Cloud with data residency](https://docs.github.com/en/enterprise-cloud@latest/admin/data-residency)
- [GitHub CLI extensions](https://cli.github.com/manual/gh_extension)

MIT licensed; see [LICENSE](LICENSE).
