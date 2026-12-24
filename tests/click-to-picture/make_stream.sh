#!/bin/sh
# make_stream.sh OUT.h264 [PICTURES]: what the marker app looks like after each of PICTURES presses, for fake_screen.mjs.
set -eu
w=854 h=1920
box() { printf ",drawbox=x=0:y=0:w=iw:h=ih/3:t=fill:color=0x%s:enable='eq(mod(n,4),%s)'" "$1" "$2"; }
ffmpeg -hide_banner -loglevel error -y -f lavfi \
  -i "color=white:s=${w}x$h:r=60,drawgrid=w=97:h=137:t=3:color=0x20242c$(box d02020 0)$(box 20a020 1)$(box 2040d0 2)$(box d0c020 3)" \
  -frames:v "${2:-400}" -pix_fmt yuv420p -c:v libx264 -profile:v main -preset fast -tune zerolatency -b:v 8M \
  -x264-params "aud=1:keyint=infinite:scenecut=0:bframes=0:slices=1:sliced-threads=0:repeat-headers=1" -f h264 "$1"
printf '{"width":%s,"height":%s}\n' "$w" "$h" >"$1.json"
