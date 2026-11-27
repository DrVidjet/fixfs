#!/bin/bash
# Тесты fixfs на образах-файлах (root не нужен).
# Каждый случай: портим ФС -> fixfs -n должен найти проблему (rc=1)
#                -> fixfs -y чинит -> fixfs -n чисто (rc=0) -> данные на месте.
set -u
ROOT=$(readlink -f "$(dirname "$0")/..")
W=$(mktemp -d); trap 'rm -rf "$W"' EXIT
FIXFS=${FIXFS:-$W/fixfs}
[ -x "$FIXFS" ] || (cd "$ROOT" && go build -o "$FIXFS" .) || { echo "сборка не удалась"; exit 2; }
export HOME=$W/home; mkdir -p "$HOME"
cd "$W" || exit 2
mkdir src; echo "привет" > src/text.txt; head -c 200000 /dev/urandom > src/blob.bin

mk() { # mk тип — чистый образ 300 МиБ
  rm -f "$1.img"; truncate -s 300M "$1.img"
  case $1 in
    exfat) mkfs.exfat -L TX "$1.img" ;;
    vfat)  mkfs.fat -F32 -n TF "$1.img" && mcopy_maybe ;;
    ntfs)  mkfs.ntfs -F -f -Q -L TN "$1.img" ;;
    ext4)  mkfs.ext4 -F -q -L TE -d src "$1.img" ;;
  esac >/dev/null 2>&1 || { echo "mkfs $1 failed"; exit 2; }
}
mcopy_maybe() { command -v mcopy >/dev/null && mcopy -i vfat.img src/text.txt ::/text.txt; true; }
poke() { printf '%b' "$3" | dd of="$1" bs=1 seek="$2" conv=notrunc status=none; }
zero() { dd if=/dev/zero of="$1" bs="$2" seek="${3:-0}" count="${4:-1}" conv=notrunc status=none; }

PASS=0 FAILN=0
expect() { # expect описание ожидаемый_rc команда...
  local d=$1 want=$2; shift 2
  local out; out=$("$@" 2>&1); local rc=$?
  if [ "$rc" = "$want" ]; then PASS=$((PASS+1)); else
    FAILN=$((FAILN+1)); echo "FAIL: $d (rc=$rc, ждали $want)"; printf '    %s\n' "${out//$'\n'/$'\n'    }"; fi
}
case_() { # case_ имя образ
  expect "$1: порча обнаружена" 1 "$FIXFS" -n "$2"
  expect "$1: починка" 0 "$FIXFS" -y "$2"
  expect "$1: после починки чисто" 0 "$FIXFS" -n "$2"
}

for t in exfat vfat ntfs ext4; do mk $t; expect "$t: чистая ФС" 0 "$FIXFS" -n $t.img; done

mk exfat; poke exfat.img 106 '\x02';            case_ "exfat dirty"        exfat.img
mk exfat; zero exfat.img 512 0 2;               case_ "exfat boot затёрт"  exfat.img
mk vfat;  poke vfat.img 65 '\x01';              case_ "vfat dirty"         vfat.img
mk vfat;  zero vfat.img 512 0 1;                case_ "vfat boot затёрт"   vfat.img
mk ntfs;  zero ntfs.img 512 0 1;                case_ "ntfs boot затёрт"   ntfs.img
mk ext4;  debugfs -w -R "sif /blob.bin links_count 7" ext4.img >/dev/null 2>&1
                                                case_ "ext4 ошибка inode"  ext4.img
mk ext4;  zero ext4.img 1024 1 1;               case_ "ext4 суперблок затёрт" ext4.img
# данные ext4 пережили восстановление суперблока
expect "ext4: файл цел" 0 bash -c 'debugfs -R "cat /text.txt" ext4.img 2>/dev/null | grep -q привет'

mk ext4; zero ext4.img 1M 0 300   # всё затёрто — нечего восстанавливать
expect "пустой образ: не трогаем" 0 "$FIXFS" -n ext4.img

echo "passed: $PASS, failed: $FAILN"
[ $FAILN = 0 ]
