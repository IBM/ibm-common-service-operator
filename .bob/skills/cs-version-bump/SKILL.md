---
name: cs-version-bump
description: Use when the user wants to bump, update, or release a new version of ibm-common-service-operator (e.g. "bump version from 4.19.5 to 4.19.6") — replaces the old version string across version.go, Makefile, Helm charts, CSVs, config, README and scripts.
metadata:
  argument-hint: "[old-version] [new-version]"
---

# Bump ibm-common-service-operator version

Replaces the operator version string everywhere it is hard-coded in this repo.

## Step 1 — Determine versions

- New version: from the user's request or `/cs-version-bump` arguments.
- Old version: read `Version` in `version/version.go` (the source of truth). If the user gave an old version that differs, confirm with `ask_followup_question`.
- Both must match `^[0-9]+\.[0-9]+\.[0-9]+$`.

## Step 2 — Find occurrences

Run (replace `OLD` with the old version, escaping dots):

```
grep -rn 'OLD' --exclude-dir=.git --exclude-dir=vendor .
```

Files known to contain the version (last bump 4.19.5 -> 4.19.6):

- `version/version.go` (`Version`)
- `Makefile` (`LATEST_VERSION`)
- `common/scripts/multiarch_image.sh` (`RELEASE_VERSION` default)
- `config/manager/kustomization.yaml` (`newTag`)
- `config/ibm-common-service-operator.yaml` (image tag)
- `config/manifests/bases/ibm-common-service-operator.clusterserviceversion.yaml` (containerImage, operatorVersion, README "Operator versions" list, images)
- `bundle/manifests/ibm-common-service-operator.clusterserviceversion.yaml` (containerImage, `olm.skipRange` upper bound, operatorVersion, `metadata.name` `ibm-common-service-operator.vX.Y.Z`, README list, `spec.version`, images incl. `cpfs-oadp-plugins`)
- `helm/Chart.yaml` and `helm-cluster-scoped/Chart.yaml` (`version`, `appVersion`)
- `helm-migration/Chart.yaml` (`version`, `appVersion`) — uses a different format: `X.Y.Z` becomes `0.0.XYZ` (e.g. 4.19.5 -> `0.0.4195`, 4.19.6 -> `0.0.4196`). Not caught by the plain grep/sed, so bump it separately.
- `helm/templates/operator-deployment.yaml` (operator image tag)
- `testdata/deploy/deploy.yaml` (`operatorVersion`)
- `README.md` ("Operator versions" list)

Flag any hit outside this list to the user before changing it.

## Step 3 — Replace

```
grep -rlF 'OLD' --exclude-dir=.git --exclude-dir=vendor . | xargs sed -i 's/OLD_ESCAPED/NEW/g'
```

where `OLD_ESCAPED` has dots escaped (e.g. `4\.19\.5`).

Then bump the migration chart, whose format is `0.0.<X><Y><Z>` (dots removed):

```
sed -i 's/0\.0\.OLD_NODOTS/0.0.NEW_NODOTS/g' helm-migration/Chart.yaml
```

e.g. `0.0.4195` -> `0.0.4196`.

## Step 4 — Verify

1. `grep -rn 'OLD' --exclude-dir=.git --exclude-dir=vendor .` must return nothing, and `grep -n 'OLD_NODOTS' helm-migration/Chart.yaml` must return nothing.
2. `git diff --stat` — expect ~13 files, the same number of insertions and deletions.
3. Check `git diff` for `olm.skipRange` and the bundle CSV `name`/`spec.version` lines.
4. Run `go build ./...` if Go is available.

## Step 5 — Report

List changed files and mention judgement calls: the README/CSV "Operator versions" list is replaced (not appended), and generated files (bundle, config) are edited directly rather than regenerated. Ask the user if they want the old version kept in that list.
