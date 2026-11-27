#!/bin/bash
# Интеграционный тест для macOS: образ диска -> флаг dirty / порча boot-сектора
# -> fixfs находит -> чинит -> чисто. sudo в CI без пароля.
set -u
FIXFS=$(cd "$(dirname "$0")/.." && pwd)/fixfs
W=$(mktemp -d)
FAILN=0

expect() { # expect описание код аргументы...
  local d=$1 want=$2; shift 2
  local out; out=$(sudo "$FIXFS" "$@" 2>&1); local rc=$?
  if [ "$rc" = "$want" ]; then echo "ok: $d"; else
    FAILN=$((FAILN+1)); echo "FAIL: $d (код $rc, ждали $want)"; echo "$out"; fi
}

# patch_byte устройство смещение байт — выровненная запись целого сектора
patch_byte() {
  sudo python3 - "$@" <<'EOF'
import os, sys
dev, off, val = sys.argv[1], int(sys.argv[2]), int(sys.argv[3], 0)
fd = os.open(dev, os.O_RDWR)
base = off // 4096 * 4096
b = bytearray(os.pread(fd, 4096, base)); b[off - base] = val
os.pwrite(fd, bytes(b), base); os.close(fd)
EOF
}

for fs in ExFAT "MS-DOS FAT32"; do
  img=$W/${fs// /_}.dmg
  att=
  for try in 1 2 3; do  # hdiutil на раннерах иногда спотыкается — повторяем
    rm -f "$img"
    hdiutil create -quiet -size 300m -fs "$fs" -volname TEST -layout MBRSPUD "$img" &&
      att=$(hdiutil attach "$img") && break
    echo "hdiutil: попытка $try не удалась"; sleep 3
  done
  [ -n "$att" ] || { echo "FAIL: $fs: не создать образ диска"; FAILN=$((FAILN+1)); continue; }
  echo "$att"
  disk=$(awk 'NR==1{print $1}' <<<"$att" | sed 's#/dev/##')
  part=$(awk '/\/Volumes\//{print $1}' <<<"$att" | sed 's#/dev/##')
  diskutil list "$disk"
  diskutil unmount "/dev/$part" >/dev/null

  expect "$fs: чистый" 0 -force -n "$part"
  if [ "$fs" = ExFAT ]; then
    patch_byte "/dev/r$part" 106 2                       # VolumeDirty
    expect "$fs: dirty найден" 1 -force -n "$part"
    expect "$fs: починка" 0 -force -y "$part"
    expect "$fs: после починки чисто" 0 -force -n "$part"
  fi
  sudo dd if=/dev/zero of="/dev/r$part" bs=512 count=1 conv=notrunc 2>/dev/null  # убить boot-сектор
  expect "$fs: boot затёрт найден" 1 -force -n "$part"
  expect "$fs: восстановление из копии" 0 -force -y "$part"
  expect "$fs: после восстановления чисто" 0 -force -n "$part"
  hdiutil detach -quiet "/dev/$disk" || hdiutil detach -force "/dev/$disk"
done

expect "внутренний диск без -force — отказ" 2 -n disk0
rm -rf "$W"
[ $FAILN = 0 ]
