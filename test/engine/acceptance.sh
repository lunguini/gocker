#!/usr/bin/env bash
# Acceptance suite for Docker Engine mode: drives the real docker CLI through
# gocker and checks what users see. Parts are independent and run in parallel.
#
#   test/engine/acceptance.sh [part ...]     default: all parts
#
# Uses the gocker configured in $HOME. Run it with a scratch HOME and a
# separate sharedVM.profile to keep it away from real containers.
set -uo pipefail

GOCKER=${GOCKER:-gocker}
IMAGE=${IMAGE:-mirror.gcr.io/library/alpine:3.22}
PARTS="run io files ports udp hostnet hostaccess compose build api lifecycle"
SOCK="$HOME/.gocker/gocker.sock"

d() { "$GOCKER" "$@"; }
pass() { echo "ok    $PART: $1"; }
fail() { echo "FAIL  $PART: $1${2:+ -- got: ${2:0:200}}"; echo x >>"$FAILS"; }
is() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1" "$2"; fi; }
has() { case "$2" in *"$3"*) pass "$1" ;; *) fail "$1" "$2" ;; esac; }
code() { "$@" >/dev/null 2>&1; echo $?; }
wait_for() { for _ in $(seq 1 60); do "$@" >/dev/null 2>&1 && return 0; sleep 0.25; done; return 1; }

part_run() {
  is "output" "$(d run --rm "$IMAGE" echo hi)" "hi"
  is "exit code" "$(code d run --rm "$IMAGE" sh -c 'exit 7')" 7
  is "missing command is 127" "$(code d run --rm "$IMAGE" nosuchcmd)" 127
  is "user" "$(d run --rm --user 1000:1000 "$IMAGE" id -u)" 1000
  is "entrypoint" "$(d run --rm --entrypoint /bin/echo "$IMAGE" x y)" "x y"
  is "env and workdir" "$(d run --rm -e A=1 -w /usr "$IMAGE" sh -c 'echo $A $PWD')" "1 /usr"
  is "memory limit" "$(d run --rm -m 64m "$IMAGE" cat /sys/fs/cgroup/memory.max)" 67108864
  is "cpu limit" "$(d run --rm --cpus 0.5 "$IMAGE" cat /sys/fs/cgroup/cpu.max)" "50000 100000"
  is "read-only" "$(code d run --rm --read-only "$IMAGE" touch /x)" 1
  has "privileged" "$(d run --rm --privileged "$IMAGE" sh -c 'mount -t tmpfs x /mnt && echo mounted')" mounted
  has "internet" "$(d run --rm "$IMAGE" sh -c 'wget -qO- http://example.com | head -c 300')" "Example Domain"
  d run -d --name acc-run "$IMAGE" sleep 300 >/dev/null
  is "exec exit code" "$(code d exec acc-run sh -c 'exit 9')" 9
  is "exec user and env" "$(d exec -u 1 -e Z=q acc-run sh -c 'echo $(id -u)$Z')" 1q
  is "inspect running" "$(d inspect -f '{{.State.Running}}' acc-run)" true
  has "ps filter" "$(d ps --filter name=acc-run --format '{{.Names}} {{.Image}}')" "acc-run $IMAGE"
  has "stats" "$(d stats --no-stream --format '{{.Name}}' acc-run)" acc-run
  has "top" "$(d top acc-run)" "sleep 300"
  is "kill" "$(d kill acc-run)" acc-run
  is "wait returns 137" "$(d wait acc-run)" 137
  is "rm" "$(d rm acc-run)" acc-run
}

part_io() {
  is "stdin round trip 64 MB" "$(head -c 67108864 /dev/zero | d run -i --rm "$IMAGE" sha256sum | cut -c1-16)" \
    "$(head -c 67108864 /dev/zero | shasum -a 256 | cut -c1-16)"
  is "output after stdin ends" "$(printf abc | d run -i --rm "$IMAGE" sh -c 'cat; sleep 0.5; echo def')" abcdef
  d run -d --name acc-io "$IMAGE" sh -c 'i=0; while true; do echo line $i; i=$((i+1)); sleep 0.1; done' >/dev/null
  is "exec -i" "$(printf 'a\nb\n' | d exec -i acc-io wc -l | tr -d ' ')" 2
  sleep 1
  is "logs --tail" "$(d logs --tail 3 acc-io | wc -l | tr -d ' ')" 3
  is "logs -f delivers live" "$(timeout_cmd 5 "$GOCKER" logs -f --tail 0 acc-io 2>/dev/null | head -3 | wc -l | tr -d ' ')" 3
  has "tty" "$(script -q /dev/null "$GOCKER" run --rm -t "$IMAGE" tty </dev/null)" /dev/
  d rm -f acc-io >/dev/null
  d run -d --name acc-io2 "$IMAGE" sh -c 'echo out; echo err >&2' >/dev/null; d wait acc-io2 >/dev/null
  is "stderr is separate" "$(d logs acc-io2 2>/dev/null)" out
  d rm acc-io2 >/dev/null
}

part_files() {
  local w=$WORK/files; mkdir -p "$w/ro"; echo host >"$w/f"
  is "bind mount" "$(d run --rm -v "$w:$w" "$IMAGE" cat "$w/f")" host
  d run --rm -v "$w:/m" "$IMAGE" sh -c 'echo guest >/m/new'
  is "container writes reach the Mac" "$(cat "$w/new")" guest
  is "relative bind" "$(cd "$w" && d run --rm -v ./f:/f "$IMAGE" cat /f)" host
  is "--mount bind" "$(d run --rm --mount "type=bind,source=$w,target=/m,readonly" "$IMAGE" cat /m/f)" host
  is "read-only bind" "$(code d run --rm -v "$w:/m:ro" "$IMAGE" touch /m/x)" 1
  local t; t=$(mktemp -d /tmp/gocker-acc.XXXX); echo tmp >"$t/f"
  is "/tmp" "$(d run --rm -v "$t:/m" "$IMAGE" cat /m/f)" tmp
  rm -r "$t"
  has "unshared path is refused" "$(d run --rm -v /Library/Fonts:/m "$IMAGE" ls /m 2>&1)" "not shared"
  d run -d --name acc-ev1 -v "$w:/m" "$IMAGE" inotifyd - /m >/dev/null; sleep 1.5
  before=$(stat -f '%Fm %Fc %Sp' "$w/ro"); echo x >"$w/changed-on-mac"
  has "changes on the Mac raise file events" "$(wait_for bash -c "'$GOCKER' logs acc-ev1 2>&1 | grep -q changed-on-mac"; d logs acc-ev1 2>&1 | tr '\n' ' ')" "changed-on-mac"
  is "and leave other files alone" "$(stat -f '%Fm %Fc %Sp' "$w/ro")" "$before"
  d rm -f acc-ev1 >/dev/null
  d volume create acc-vol >/dev/null
  d run --rm -v acc-vol:/v "$IMAGE" sh -c 'echo kept >/v/f'
  is "named volume" "$(d run --rm -v acc-vol:/v "$IMAGE" cat /v/f)" kept
  d volume rm acc-vol >/dev/null
  d run -d --name acc-cp "$IMAGE" sleep 100 >/dev/null
  d cp "$w/f" acc-cp:/copied; is "cp in" "$(d exec acc-cp cat /copied)" host
  d cp acc-cp:/etc/alpine-release "$w/rel"; has "cp out" "$(cat "$w/rel")" "3."
  is "non-root can write a bind mount it owns" "$(d run --rm --user "$(id -u):$(id -g)" -v "$w:/m" "$IMAGE" sh -c 'echo u >/m/u && cat /m/u')" u
  is "chown on a bind mount does not fail" "$(code d run --rm -v "$w:/m" "$IMAGE" chown 999:999 /m/u)" 0
  d rm -f acc-cp >/dev/null
}

part_ports() {
  local serve='while true; do printf "HTTP/1.0 200 OK\r\n\r\nweb" | nc -l -p 80; done'
  d run -d --name acc-p1 -p 18080:80 "$IMAGE" sh -c "$serve" >/dev/null
  is "published on localhost at once" "$(curl -s --retry 3 --retry-connrefused --retry-delay 1 http://localhost:18080)" web
  has "docker ps shows the address" "$(d ps --filter name=acc-p1 --format '{{.Ports}}')" "127.0.0.1:18080->80/tcp"
  is "taken port fails the start" "$(code d run --rm -p 18080:80 "$IMAGE" true)" 125
  is "still published after that" "$(sleep 0.3; curl -s --retry 3 --retry-connrefused --retry-delay 1 http://localhost:18080)" web
  nc -l 127.0.0.1 18081 >/dev/null & local nc=$!; sleep 0.3
  has "port used on the Mac is reported" "$(d run --rm -p 18081:80 "$IMAGE" true 2>&1)" "already in use on this Mac"
  kill $nc 2>/dev/null
  d run -d --name acc-p2 -p 80 "$IMAGE" sh -c "$serve" >/dev/null
  local p; p=$(d port acc-p2 80 | head -1 | sed 's/.*://')
  is "random port" "$(curl -s --retry 3 --retry-connrefused --retry-delay 1 "http://127.0.0.1:$p")" web
  d stop -t 0 acc-p1 >/dev/null
  is "closed after stop" "$(wait_for bash -c '! nc -z 127.0.0.1 18080' && echo closed)" closed
  d start acc-p1 >/dev/null
  is "back after start" "$(curl -s --retry 3 --retry-connrefused --retry-delay 1 http://localhost:18080)" web
  d rm -f acc-p1 acc-p2 >/dev/null
}

part_hostnet() {
  d run -d --name acc-hn --network host "$IMAGE" sh -c "echo from-host-net >/tmp/f; nc -lk -p 18092 -e cat /tmp/f" >/dev/null
  has "port of a --network host container" "$(wait_for bash -c "nc -w 2 127.0.0.1 18092 </dev/null | grep -q from-host-net"; nc -w 2 127.0.0.1 18092 </dev/null)" "from-host-net"
  d rm -f acc-hn >/dev/null; sleep 1
  is "closed after it is removed" "$(nc -z -w 1 127.0.0.1 18092 2>/dev/null; echo $?)" 1
}

part_udp() {
  d run -d --name acc-udp -p 18090:9/udp "$IMAGE" sh -c 'nc -u -l -p 9 -e cat' >/dev/null; sleep 0.3
  is "udp echo" "$(printf ping | nc -u -w 1 127.0.0.1 18090)" ping
  d rm -f acc-udp >/dev/null
}

part_hostaccess() {
  python3 -c '
import http.server
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(s): s.send_response(200); s.end_headers(); s.wfile.write(b"mac")
    def log_message(*a): pass
http.server.HTTPServer(("127.0.0.1",18095),H).serve_forever()' & local py=$!; sleep 0.5
  is "host.docker.internal reaches the Mac" "$(d run --rm "$IMAGE" wget -qO- http://host.docker.internal:18095)" mac
  is "also from a user-defined network" "$(d network create acc-net >/dev/null; d run --rm --network acc-net "$IMAGE" wget -qO- http://host.docker.internal:18095)" mac
  is "closed port is refused quickly" "$(code d run --rm "$IMAGE" wget -T 5 -qO- http://host.docker.internal:18096)" 1
  d network rm acc-net >/dev/null
  kill $py
  is "the Docker socket works in containers" "$(d run --rm -v /var/run/docker.sock:/var/run/docker.sock "$IMAGE" sh -c 'printf "GET /_ping HTTP/1.0\r\n\r\n" | nc local:/var/run/docker.sock 2>/dev/null | tail -1')" OK
}

part_compose() {
  local w=$WORK/compose; mkdir -p "$w"; cat >"$w/compose.yml" <<YML
name: acc
services:
  db:
    image: $IMAGE
    init: true
    command: sh -c 'sleep 1; touch /ready; sleep 300'
    volumes: [data:/data]
    healthcheck: {test: [CMD, test, -f, /ready], interval: 500ms, retries: 30}
  web:
    image: $IMAGE
    init: true
    command: sh -c 'while true; do printf "HTTP/1.0 200 OK\r\n\r\n\$\$MSG" | nc -l -p 80; done'
    environment: {MSG: "\${ACC_MSG:-none}"}
    ports: ["18085:80"]
    depends_on: {db: {condition: service_healthy}}
volumes: {data: {}}
YML
  ACC_MSG=fromenv d compose -f "$w/compose.yml" up -d >/dev/null 2>&1
  is "up with health dependency, ports and env" "$(curl -s --retry 3 --retry-connrefused --retry-delay 1 http://localhost:18085)" fromenv
  is "service DNS" "$(d compose -f "$w/compose.yml" exec -T web sh -c 'ping -c1 -W2 db >/dev/null && echo ok')" ok
  is "ps" "$(d compose -f "$w/compose.yml" ps -q | wc -l | tr -d ' ')" 2
  is "down keeps volumes" "$(d compose -f "$w/compose.yml" down >/dev/null 2>&1; d volume ls -q | grep -c acc_data)" 1
  d compose -f "$w/compose.yml" down -v >/dev/null 2>&1
}

part_build() {
  local w=$WORK/build; mkdir -p "$w"; head -c 5000000 /dev/urandom >"$w/big"
  cat >"$w/Dockerfile" <<DF
FROM $IMAGE AS one
ARG WHO=nobody
COPY big /big
RUN echo "\$WHO" >/who && wc -c </big >>/who
FROM $IMAGE
COPY --from=one /who /who
CMD ["cat", "/who"]
DF
  is "buildx build" "$(code d build -t acc-img --build-arg WHO=me "$w")" 0
  is "result" "$(d run --rm acc-img | tr '\n' ' ')" "me 5000000 "
  is "context from stdin" "$(printf 'FROM %s\nRUN echo s >/s\n' "$IMAGE" | code d build -t acc-img2 -)" 0
  is "save and load" "$(d save acc-img | (d load | grep -c Loaded))" 1
  is "tag and rmi" "$(d tag acc-img acc-img3:v1 && code d rmi acc-img acc-img2 acc-img3:v1)" 0
}

part_api() {
  local c=(curl -s --unix-socket "$SOCK")
  is "ping" "$("${c[@]}" http://d/_ping)" OK
  is "engineAPI in enginevm/daemon.go is current" "$(d version --format '{{.Server.APIVersion}}')" \
    "$(sed -n 's/^const engineAPI = "\(.*\)"/\1/p' "$(dirname "$0")/../../enginevm/daemon.go")"
  is "unknown container is 404" "$("${c[@]}" -o /dev/null -w '%{http_code}' http://d/v1.45/containers/nope/json)" 404
  is "socket is private" "$(stat -f %Lp "$SOCK")" 600
  is "80 parallel requests" "$(seq 80 | xargs -P 40 -I{} "${c[@]}" -o /dev/null -w '%{http_code}\n' http://d/containers/json | sort | uniq -c | tr -s ' ')" " 80 200"
  "$GOCKER" events --format '{{.Action}}' >"$WORK/ev" 2>/dev/null & local ev=$!; sleep 0.7
  d run --rm --name acc-ev "$IMAGE" true; sleep 0.5; kill $ev
  has "events" "$(tr '\n' ' ' <"$WORK/ev")" "start"
}

part_lifecycle() {
  d run -d --name acc-always --restart always "$IMAGE" sleep 1000 >/dev/null
  is "auto-restart" "$(d exec acc-always kill 1 2>/dev/null; d kill -s KILL acc-always >/dev/null 2>&1; d start acc-always >/dev/null; wait_for d exec acc-always true && echo up)" up
  is "pause and unpause" "$(d pause acc-always >/dev/null; d unpause acc-always >/dev/null; d inspect -f '{{.State.Status}}' acc-always)" running
  is "rename and update" "$(d rename acc-always acc-a2 && d update --memory 100m --memory-swap 100m acc-a2)" acc-a2
  is "commit" "$(d commit acc-a2 acc-commit | cut -c1-7)" "sha256:"
  d rm -f acc-a2 >/dev/null; d rmi acc-commit >/dev/null
  is "prune with a filter" "$(code d container prune -f --filter label=acc-none)" 0
}

# macOS has no timeout(1).
timeout_cmd() { local s=$1; shift; "$@" & local p=$!; (sleep "$s"; kill $p 2>/dev/null) >/dev/null 2>&1 & wait $p; }

WORK=$(mktemp -d "${ACC_DIR:-$HOME}/gocker-acc.XXXXXX"); FAILS=$WORK/fails; : >"$FAILS"
d image inspect "$IMAGE" >/dev/null 2>&1 || d pull -q "$IMAGE" >/dev/null || { echo "cannot pull $IMAGE"; exit 1; }
START=$SECONDS
# shellcheck disable=SC2086
for PART in ${*:-$PARTS}; do
  (
    "part_$PART" >"$WORK/$PART.log" 2>&1 & p=$!
    for _ in $(seq 1 $((${PART_LIMIT:-50} * 5))); do kill -0 $p 2>/dev/null || exit 0; sleep 0.2; done
    pkill -P $p; kill $p; echo "FAIL  $PART: timed out" >>"$WORK/$PART.log"; echo x >>"$FAILS"
  ) &
done
wait
# shellcheck disable=SC2086
for PART in ${*:-$PARTS}; do cat "$WORK/$PART.log"; done
N=$(wc -l <"$FAILS" | tr -d ' ')
rm -r "$WORK"
echo "--- $N failed, $((SECONDS - START))s"
[ "$N" = 0 ]
