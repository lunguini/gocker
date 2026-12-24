#!/usr/bin/env bash
# Breaks the Docker Engine VM in every way it can break and checks that it
# comes back by itself with nothing lost. Never run it against a VM that
# holds real containers: use a scratch HOME and a separate sharedVM.profile.
set -uo pipefail
GOCKER=${GOCKER:-gocker}
IMAGE=${IMAGE:-mirror.gcr.io/library/alpine:3.22}
VM=${VM:?name of the test VM, e.g. gocker-engine-test}
case "$VM" in gocker-engine-*) ;; *) echo "refusing to break $VM"; exit 2 ;; esac
FAILED=0
d() { "$GOCKER" "$@"; }
is() { if [ "$2" = "$3" ]; then echo "ok    $1 (${SECONDS}s)"; else echo "FAIL  $1 -- got: ${2:0:300}"; FAILED=1; fi; }
web() { curl -s -m 5 http://localhost:18070; }
web_back() { for _ in $(seq 1 "$1"); do [ "$(web)" = web ] && { echo yes; return; }; sleep 0.5; done; echo no; }
intact() { d exec res-web cat /data/f 2>&1; }

d rm -f res-web >/dev/null 2>&1; d volume create res-vol >/dev/null
d run -d --name res-web --restart always -v res-vol:/data -p 18070:80 "$IMAGE" sh -c \
  'echo precious >/data/f; trap "echo clean >/data/exit; exit 0" TERM; while true; do printf "HTTP/1.0 200 OK\r\n\r\nweb" | nc -l -p 80 & wait $!; done' >/dev/null
is "baseline" "$(web_back 10)" yes

# Without any docker command: recovery must not wait for one.
container exec "$VM" pkill -9 -x dockerd
is "dockerd killed: port back" "$(sleep 1; web_back 60)" yes
is "dockerd killed: next command works" "$(intact)" precious

pkill -f "exec -i $VM /gocker/vmagent link"
is "link killed: port back" "$(web_back 60)" yes

pid=$(cat "$HOME/.gocker/daemon.pid"); kill -9 "$pid"
is "daemon killed: next command works" "$(intact)" precious
is "daemon killed: port back" "$(web_back 20)" yes

pkill -9 -f "container-runtime-linux.*--uuid $VM( |\$)"; sleep 1
is "VM killed: next command works" "$(intact)" precious
is "VM killed: port back" "$(web_back 20)" yes

# A hung VM: its process exists but does nothing.
pkill -STOP -f "com.apple.Virtualization.VirtualMachine" -n
d ps >/dev/null 2>&1 # may fail, but must not hang for good
is "VM frozen: next command works" "$(intact)" precious
is "VM frozen: port back" "$(web_back 20)" yes

d daemon stop >/dev/null
is "clean stop reaches containers" "$(d exec res-web cat /data/exit 2>&1)" clean
is "stop and start: port back" "$(web_back 20)" yes

container delete -f "$VM" >/dev/null 2>&1; sleep 1
is "VM deleted: images, volumes and containers kept" "$(intact)" precious

d rm -f res-web >/dev/null; d volume rm res-vol >/dev/null
echo "--- ${SECONDS}s"; exit $FAILED
