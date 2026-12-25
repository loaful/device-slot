#!/bin/bash
# The one phone session of a release: the leases and the picture of this build
# beside the released one, on the Pixel 9 of the other Mac. Everything is
# prepared beforehand. It needs nobody and no unlocked screen, begins no part
# that would end after an hour, and gives the phone back whatever happens.
#
#   phone-session.sh prepare   builds into $WORK; needs no phone
#   phone-session.sh check     says whether both Macs and the phone are ready; reads only
#   phone-session.sh all       check, relay and field: about 40 minutes
#   phone-session.sh relay     scripts/record-relay-picture-phone.py
#   phone-session.sh field     scripts/record-field.py
#   phone-session.sh field:picture-relay,relay-start  some rows again (relay: the same way), for
#                              one that says it is spoiled by the load of this Mac, whatever it shows
#
# WORK        a scratch folder (default /tmp/agent-scratch/ds-phone-session)
# PHONE_HOST  how ssh reaches the other Mac
# OLD         the released device-slot (default: the installed one)
#
# The rows go into docs/evidence as they are done. No program here starts, stops
# or restarts an adb server: scripts/adb-socket.py takes the place of adb. The
# network of neither Mac is touched.
set -uo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
export WORK=${WORK:-/tmp/agent-scratch/ds-phone-session}
: "${PHONE_HOST:?the ssh name of the other Mac}"
LIMIT=3600
say() { echo "$(date +%T) $*"; }
die() { say "STOP: $*"; exit 1; }
far() { ssh -o BatchMode=yes -o ConnectTimeout=8 -o ControlPath=none "$PHONE_HOST" "$1"; }
far_adb() { far "python3 -I - $*" < "$root/scripts/adb-socket.py"; } # no adb program runs there
far_shell() { far_adb "-s $PHONE_SERIAL shell '$1'"; }
broker() { python3 -I -c 'import json,os;print(json.load(open(os.path.expanduser("~/.device-slot/lend/config.json")))["brokers"][0])'; }

serials() {
  PHONE_SERIAL=$(far_adb devices -l | awk '/usb:/ && /model:Pixel_9 / {print $1}')
  [ -n "$PHONE_SERIAL" ] || die "no Pixel 9 on USB there, or no adb server runs"
  PHONE_BROKER=$(broker)
  export PHONE_SERIAL PHONE_BROKER
}

fits() { # fits MINUTES: whether a part that may take so long ends within the limit
  [ -f "$WORK/began" ] || date +%s > "$WORK/began"
  local gone=$(($(date +%s) - $(cat "$WORK/began")))
  [ $((gone + $1 * 60)) -le $LIMIT ] || die "$gone seconds are gone, and the next part may take $1 minutes"
}

prepare() {
  mkdir -p "$WORK/b" && chmod 700 "$WORK"
  (cd "$root" && [ -z "$(git status --porcelain -- cmd internal go.mod go.sum third_party)" ] && make build >/dev/null) || die "build"
  cp "$root/bin/device-slot" "$WORK/b/new" && cp "${OLD:-$(command -v device-slot)}" "$WORK/b/old" || die "copy"
  rm -f "${WORK:?}/began"
  for b in "$WORK"/b/*; do echo "$(basename "$b") $("$b" --json version | python3 -I -c 'import json,sys;d=json.load(sys.stdin)["data"];print(d["version"],d["commit"][:9])')"; done
}

check() {
  local bad=0
  no() { say "NOT READY: $*"; bad=1; }
  [ -x "$WORK/b/new" ] || no "run prepare first"
  serials
  far 'python3 -I - <<"P"
import datetime,os,re,subprocess
# The adb server has lost the network, or a phone left, within ten minutes?
t=subprocess.run(["getconf","DARWIN_USER_TEMP_DIR"],capture_output=True,text=True).stdout.strip()
p=os.path.join(t,"adb.%d.log"%os.getuid()); now=datetime.datetime.now(); seen={"No route to host":0,"connection terminated":0}
with open(p,"rb") as f:
    f.seek(max(0,os.path.getsize(p)-3000000))
    for l in f.read().decode(errors="replace").splitlines():
        m=re.search(r"(\d\d)-(\d\d) (\d\d):(\d\d):(\d\d)",l)
        if m and any(k in l for k in seen):
            a=datetime.datetime(now.year,*map(int,m.groups()))
            if datetime.timedelta(0)<=now-a<datetime.timedelta(minutes=10):
                for k in seen: seen[k]+=k in l
print("NOT READY: adb there, last ten minutes:" if any(seen.values()) else "adb there is healthy:",seen)
raise SystemExit(any(seen.values()))
P' || bad=1
  far_shell "dumpsys window | grep -o -E mDreamingLockscreen=[a-z]+; dumpsys power | grep -E ^.*mWakefulness=; dumpsys battery | grep -E \"level|temperature\"" | sort -u | tr '\n' ' '; echo
  far_shell "dumpsys window" | grep -q mDreamingLockscreen=false || no "the Pixel 9 is locked"
  far "ls ~/.device-slot/leases ~/.device-slot/cleanup_pending 2>/dev/null | grep -qF '$PHONE_SERIAL'" && no "the Pixel 9 is leased or parked"
  say "load here and there: $(sysctl -n vm.loadavg) $(far 'sysctl -n vm.loadavg')"
  curl -fs -o /dev/null -m 10 "${PHONE_BROKER%/}/healthz" || no "the broker does not answer"
  [ $bad = 0 ] && say "READY"
  return $bad
}

relay() {
  serials; fits 23 # its own limit is 20 minutes, and 2 for giving the phone back
  (cd "$root" && scripts/record-relay-picture-phone.py --before "$WORK/b/old" --after "$WORK/b/new" ${rows:+--rows "$rows"} --record > "$WORK/relay.json" 2> "$WORK/relay.log")
}

field() {
  serials; fits 36 # 33 and 2
  (cd "$root" && scripts/record-field.py --old "$WORK/b/old" --new "$WORK/b/new" ${rows:+--rows "$rows"} --out "$WORK/field.json" --record >/dev/null 2> "$WORK/field.log")
}

[ $# -gt 0 ] || { sed -n '2,21p' "$0"; exit 2; }
[ "$1" = prepare ] || caffeinate -ims -w $$ &
for part in "$@"; do
  rows= && [[ $part == *:* ]] && rows=${part#*:} part=${part%%:*}
  case $part in
  prepare | check | relay | field) $part ;;
  all) check && relay && field ;;
  *) die "no such part: $part" ;;
  esac || die "$part"
  say "done: $part"
done
