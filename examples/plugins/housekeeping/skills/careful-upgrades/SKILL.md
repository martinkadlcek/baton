---
name: careful-upgrades
description: Use before changing the version of a dependency, a base image or a language runtime. How to upgrade in steps that can be reviewed and undone.
---

# Careful upgrades

1. **One dependency at a time.** One commit each, with its lockfile change. Only packages that must move together share one.
2. **Read what changed** between the two versions: the changelog, the breaking changes and the minimum runtime. If you cannot
   read them from where you run, say so in your report instead of guessing.
3. **Find every use** in this project of what was removed or changed before you touch the version.
4. **Run the tests before and after.** A test that failed before is not yours to fix here; name it.
5. **Never loosen a check to make an upgrade pass**: no skipped test, no ignored advisory, no wider version range.
6. **Report** the old and the new version, what you had to change and why, and what you could not verify.

For a major version read `major-versions.md` first.
