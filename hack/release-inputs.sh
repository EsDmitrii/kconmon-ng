#!/usr/bin/env bash
# Validate the source files before helm package overrides both versions.
# Print only the selected section for GoReleaser, including its heading.
set -euo pipefail

version=${1:?expected a release version without the v prefix}
if ! [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$ ]]; then
  echo "Invalid release version: $version" >&2
  exit 1
fi

# A prerelease uses the chart and notes of the stable release it previews.
base=${version%%-*}
chart=charts/kconmon-ng/Chart.yaml
chart_version=$(awk '$1 == "version:" {print $2; exit}' "$chart")
app_version=$(awk '$1 == "appVersion:" {gsub(/"/, "", $2); print $2; exit}' "$chart")
if [[ "$chart_version" != "$base" || "$app_version" != "$base" ]]; then
  echo "Chart.yaml has version=$chart_version appVersion=$app_version, expected $base for v$version" >&2
  exit 1
fi

awk -v want="## kconmon-ng v${base}" '
  /^## kconmon-ng v/ {selected = ($0 == want); if (selected) matches++}
  selected {print}
  selected && $0 != want && /[^[:space:]]/ {body = 1}
  END {
    if (matches != 1 || !body) {
      print "Expected one nonempty section headed " want " in RELEASE_NOTES.md" > "/dev/stderr"
      exit 1
    }
  }
' RELEASE_NOTES.md
