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
web() { curl -s -m 5 "http://localhost:$PORT"; }
web_back() { for _ in $(seq 1 "$1"); do [ "$(web)" = web ] && { echo yes; return; }; sleep 0.5; done; echo no; }
intact() { d exec $C cat /data/f 2>/dev/null; }

C=res-$$ PORT=${PORT:-18072}
d run -d --name $C --restart always -v $C:/data -p $PORT:80 "$IMAGE" sh -c \
  'echo precious >/data/f; trap "echo clean >/data/exit; exit 0" TERM; while true; do printf "HTTP/1.0 200 OK\r\n\r\nweb" | nc -l -p 80 & wait $!; done' >/dev/null
is "baseline" "$(web_back 10)" yes

sleep 7 # let the disk settle; what a power cut may lose is not the point here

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
sleep 7

# A hung VM: its process exists but does nothing. Slow on purpose, because a
# busy VM must not be mistaken for a hung one: 2 minutes, up to 7 on a Mac
# under heavy load.
# Found by the test VM's own disk, so that no other VM on this Mac is touched.
root=$(ps -axo command | sed -n "s/.*container-runtime-linux start --root \(.*\) --uuid $VM.*/\1/p" | head -1)
frozen=$(lsof -t "$root"/*.ext4 2>/dev/null | sort -u | while read -r p; do
  ps -o command= -p "$p" | grep -q Virtualization.VirtualMachine && echo "$p"; done)
if [ -n "$frozen" ]; then kill -STOP "$frozen"; else is "find the VM process" "" found; fi
sleep 40 # until the daemon notices
is "VM frozen: next command works" "$(intact)" precious
is "VM frozen: port back" "$(web_back 20)" yes

d daemon stop >/dev/null
is "clean stop reaches containers" "$(d exec $C cat /data/exit 2>/dev/null)" clean
is "stop and start: port back" "$(web_back 20)" yes

container delete -f "$VM" >/dev/null 2>&1; sleep 1
is "VM deleted: images, volumes and containers kept" "$(intact)" precious

d rm -f $C >/dev/null; d volume rm $C >/dev/null
echo "--- ${SECONDS}s"; exit $FAILED
