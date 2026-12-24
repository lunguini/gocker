#!/usr/bin/env bash
# with-test-vm.sh HOME_DIR SCRIPT [ARGS...]: runs a test script with a scratch
# home and a VM profile of its own, away from the user's containers.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
DIR=$1; shift
mkdir -p "$DIR/.gocker" "$DIR/work" "$DIR/docker"
[ -f "$DIR/.gocker/config.yaml" ] || cat >"$DIR/.gocker/config.yaml" <<YML
isolation: shared
sharedVM:
  engine: docker
  profile: test
  cpus: 4
  memory: 4G
  workspaceDirs: ["$DIR/work", "$ROOT/test"]
YML
# Plugins (compose, buildx) are found through the docker config folder.
[ -e "$DIR/docker/cli-plugins" ] || { [ -d "$HOME/.docker/cli-plugins" ] && ln -s "$HOME/.docker/cli-plugins" "$DIR/docker/cli-plugins"; } || true
export HOME=$DIR DOCKER_CONFIG=$DIR/docker ACC_DIR=$DIR/work GOCKER=$ROOT/gocker VM=gocker-engine-test
status=0; "$@" || status=$?
"$GOCKER" daemon stop
exit $status
