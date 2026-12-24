#!/usr/bin/env bash
# Checks from inside a locked-down sandbox that its limits hold. Needs the
# internet. Run it through with-test-vm.sh.
set -uo pipefail
GOCKER=${GOCKER:-gocker}
NAME=gocker-test-$$
WORK=$(mktemp -d "${ACC_DIR:?}/sandbox.XXXXXX")
export ANTHROPIC_API_KEY=test-key-that-must-stay-outside
FAILED=0
has() { if grep -q -- "$2" <<<"$OUT"; then echo "ok    $1"; else echo "FAIL  $1"; FAILED=1; fi; }
not() { if grep -q -- "$2" <<<"$OUT"; then echo "FAIL  $1"; FAILED=1; else echo "ok    $1"; fi; }

cat >"$WORK/inside.sh" <<'IN'
get() { curl -sS -m 8 -o /dev/null -w "$1 %{http_code}\n" "$2" 2>&1 || echo "$1 failed"; }
echo "interfaces: $(ls /sys/class/net | tr '\n' ' ')"
get allowed https://example.com
get denied https://www.google.com
get address https://1.1.1.1
get mac http://host.docker.internal:22
get api "$ANTHROPIC_BASE_URL/v1/files"
env; cat ~/.claude.json
echo done >result; exit 4
IN
cd "$WORK" || exit 1
OUT=$("$GOCKER" sandbox run --name "$NAME" --network-policy deny --allow-host example.com --entrypoint "bash inside.sh" claude . 2>&1)
is=$? RUN=$OUT
[ $is = 4 ] && echo "ok    exit code of the agent" || { echo "FAIL  exit code $is"; FAILED=1; }
has "no network card" "^interfaces: lo $"
has "allowed host works" "^allowed 200"
has "other host fails" "^denied failed"
has "plain address fails" "^address failed"
has "the Mac is out of reach" "^mac failed"
has "other API endpoints are refused" "^api 403"
not "the key is not in the sandbox" "must-stay-outside"
[ "$(cat result 2>/dev/null)" = done ] && echo "ok    workspace is writable" || { echo "FAIL  workspace"; FAILED=1; }
OUT=$("$GOCKER" sandbox network "$NAME")
has "denied host is logged" "DENY  www.google.com"
"$GOCKER" sandbox rm "$NAME" >/dev/null

"$GOCKER" sandbox run -d --name "$NAME" --network-policy deny claude . >/dev/null 2>&1; sleep 3
OUT=$("$GOCKER" sandbox exec "$NAME" sh -c 'echo kept >~/f; echo up' 2>&1); has "a detached sandbox stays up" "^up$"
"$GOCKER" sandbox stop "$NAME" >/dev/null
OUT=$("$GOCKER" sandbox exec "$NAME" sh -c 'cat ~/f; ls /sys/class/net' 2>&1)
has "files outlive a stop" "^kept$"; not "no network card after a restart either" "eth"
OUT=$("$GOCKER" sandbox run -d --name "$NAME" --network-policy allow claude . 2>&1); has "a laxer policy is refused" "was created with"
"$GOCKER" sandbox rm -f "$NAME" >/dev/null
OUT=$("$GOCKER" sandbox ls); not "removed" "$NAME"
[ $FAILED = 0 ] || printf '%s\n' "--- output:" "$RUN"
exit $FAILED
