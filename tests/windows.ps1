# Интеграционный тест для Windows (нужны права администратора — в CI они есть).
# Для каждой ФС: VHD-диск -> fsutil dirty set (как при небезопасном извлечении)
# -> fixfs -n находит (код 1) -> fixfs -y чинит -> fixfs -n чисто (код 0).
$ErrorActionPreference = 'Stop'
$exe = (Resolve-Path ./fixfs.exe).Path
$fail = 0

function Expect($what, $want, [string[]]$fargs) {
  $out = & $exe @fargs 2>&1 | Out-String
  if ($LASTEXITCODE -ne $want) {
    Write-Host "FAIL: $what (код $LASTEXITCODE, ждали $want)`n$out"
    $script:fail++
  } else { Write-Host "ok: $what" }
}

$cases = @(@{fs='exfat'; l='T'}, @{fs='ntfs'; l='U'}, @{fs='fat32'; l='V'})
foreach ($c in $cases) {
  $vhd = Join-Path $env:RUNNER_TEMP "$($c.fs).vhdx"
  @"
create vdisk file="$vhd" maximum=300 type=expandable
attach vdisk
create partition primary
format fs=$($c.fs) quick label=TEST
assign letter=$($c.l)
"@ | Set-Content -Encoding ascii "$env:RUNNER_TEMP\dp.txt"
  diskpart /s "$env:RUNNER_TEMP\dp.txt" | Out-Null
  $d = "$($c.l):"
  Set-Content "$d\hello.txt" 'привет'

  Expect "$($c.fs): чистый" 0 @('-force', '-n', $d)
  fsutil dirty set $d | Out-Null
  Expect "$($c.fs): dirty найден" 1 @('-force', '-n', $d)
  Expect "$($c.fs): починка" 0 @('-force', '-y', $d)
  Expect "$($c.fs): после починки чисто" 0 @('-force', '-n', $d)
  if ((Get-Content "$d\hello.txt") -ne 'привет') { Write-Host "FAIL: $($c.fs): файл повреждён"; $fail++ }

  "select vdisk file=`"$vhd`"`ndetach vdisk" | Set-Content -Encoding ascii "$env:RUNNER_TEMP\dp.txt"
  diskpart /s "$env:RUNNER_TEMP\dp.txt" | Out-Null
}

Expect "системный диск C: не трогаем" 2 @('-force', '-n', 'C:')
if ($fail) { throw "провалено: $fail" }
exit 0
