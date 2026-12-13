# Linger mobile source archive

The iPhone and Android clients share the React Native project in `apps/mobile`.
Start with the December 1 ZIP. Each ZIP preserves the entire client directory
at its source revision, including dotfiles, native modules, tests and assets.
The November ZIP also preserves 110 paths absent in December.

| Public source | Client files | Download |
| --- | ---: | --- |
| [December 1, 2026 · PR #685](https://github.com/simplexai-labs/linger/tree/1cf1bb360f0f3ee57b97a799eb166ad7848861eb/apps/mobile) | 357 | [1cf1bb36](linger-mobile-2026-12-01-1cf1bb36.zip) |
| [November 27, 2026 · desktop-v0.1.12-mobile.3](https://github.com/simplexai-labs/linger/tree/385c69c8e836135ddf8dc3ef860c1be1709bf99e/apps/mobile) | 448 | [385c69c8](linger-mobile-2026-11-27-385c69c8.zip) |

Extract a ZIP into a separate directory. Read `apps/mobile/README.md` there.
Each ZIP includes the matching workspace manifests, lockfile, patches,
shared TypeScript packages, mobile test gateway and selected supporting
assets and documentation. Some development tools and scripts require
the full original monorepo. The backup excludes installed dependencies,
signing credentials and compiled apps. Upstream [moved later development
to a private repository](https://github.com/simplexai-labs/linger/pull/685#issuecomment-7308522918).
These snapshots cover the public implementation only.

## Recover an earlier revision

The [Git bundle](linger-mobile-history.bundle) contains 30 distinct client
trees found in the public history of PR #685. The [index](history.tsv) maps
61 original Git revisions to these snapshots. Identical trees share a
snapshot. The bundle uses new archive commits. The original Git tree IDs,
file bytes and modes under `apps/mobile` are preserved.

Run these commands from the downloaded archive directory.

```sh
git clone linger-mobile-history.bundle recovered-mobile
git -C recovered-mobile fsck --full
git -C recovered-mobile rev-parse HEAD:apps/mobile
```

The last command should print `fb7ad96f9b5781d6b2945164b75f198c751da30b`.
To restore another snapshot, find its `bundle_commit` in the index and run
`git -C recovered-mobile switch --detach <bundle_commit>`. Compare its
`HEAD:apps/mobile` with the corresponding `mobile_tree` entry.

Use [SHA256SUMS.txt](SHA256SUMS.txt) to verify the two ZIPs, bundle and index
before extracting them. Original license and notice files accompany the
sources. The archive lives outside the active workspace packages.
