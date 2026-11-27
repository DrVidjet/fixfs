package main

// Windows: диски/разделы через PowerShell (Get-Disk/Get-Partition/Get-Volume,
// JSON — не зависит от языка системы), проверка и починка — chkdsk
// (по коду возврата), флаг «грязного» тома — FSCTL_IS_VOLUME_DIRTY.
// Сырые чтение/запись — через хэндл тома \\?\Volume{GUID}, перед записью
// том блокируется и отключается (FSCTL_LOCK_VOLUME / FSCTL_DISMOUNT_VOLUME).

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	osName      = "windows"
	exampleDisk = "2      "
	examplePart = "E:     "

	fsctlLockVolume     = 0x00090018
	fsctlUnlockVolume   = 0x0009001c
	fsctlDismountVolume = 0x00090020
	fsctlIsVolumeDirty  = 0x00090078
)

var kernel32 = windows.NewLazySystemDLL("kernel32.dll")

func consoleInit() {
	windows.SetConsoleOutputCP(65001)
	windows.SetConsoleCP(65001)
	for _, h := range []windows.Handle{windows.Stdout, windows.Stderr} {
		var mode uint32
		if windows.GetConsoleMode(h, &mode) == nil {
			windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
		}
	}
}

// launchedByDoubleClick: в консоли только наш процесс — окно закроется сразу.
func launchedByDoubleClick() bool {
	var ids [4]uint32
	n, _, _ := kernel32.NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&ids[0])), 4)
	return n == 1
}

func needUnmount() bool  { return false } // chkdsk /x сам отключает том
func syncAll()           {}
func chownToUser(string) {}

func userHome() string { h, _ := os.UserHomeDir(); return h }

func ensureAdmin() {
	if windows.GetCurrentProcessToken().IsElevated() {
		return
	}
	self, _ := os.Executable()
	args := []string{"-pause"}
	for _, a := range os.Args[1:] {
		args = append(args, syscall.EscapeArg(a))
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	exe, _ := windows.UTF16PtrFromString(self)
	params, _ := windows.UTF16PtrFromString(strings.Join(args, " "))
	if err := windows.ShellExecute(0, verb, exe, params, nil, windows.SW_NORMAL); err != nil {
		die("нужны права администратора: %v", err)
	}
	os.Exit(0)
}

// ---------- перечисление дисков ----------

const psList = `$ErrorActionPreference='SilentlyContinue'
$r = foreach ($d in Get-Disk) {
  [pscustomobject]@{
    Number=$d.Number; Name=[string]$d.FriendlyName; Bus=[string]$d.BusType; Size=$d.Size
    System=[bool]($d.IsSystem -or $d.IsBoot)
    Parts=@(foreach ($p in (Get-Partition -DiskNumber $d.Number)) {
      $v = Get-Volume -Partition $p
      [pscustomobject]@{
        Number=$p.PartitionNumber; Size=$p.Size; Type=[string]$p.Type
        Letter=$(if ([string]$p.DriveLetter -match '^[A-Za-z]$') {[string]$p.DriveLetter} else {''})
        Paths=@($p.AccessPaths); FS=[string]$v.FileSystem; Label=[string]$v.FileSystemLabel
      }
    })
  }
}
ConvertTo-Json -InputObject @($r) -Depth 5 -Compress`

type wPart struct {
	Number int
	Size   int64
	Type   string
	Letter string
	Paths  []string
	FS     string
	Label  string
}

type wDisk struct {
	Number int
	Name   string
	Bus    string
	Size   int64
	System bool
	Parts  []wPart
}

func (d *wDisk) title() string {
	return fmt.Sprintf("%d: %s %s (%s)", d.Number, humanSize(d.Size), d.Name, d.Bus)
}

func (d *wDisk) removable() bool {
	switch strings.ToUpper(d.Bus) {
	case "USB", "SD", "MMC":
		return true
	}
	return false
}

func listDisks() ([]wDisk, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", psList).Output()
	if err != nil {
		return nil, fmt.Errorf("powershell Get-Disk: %v", err)
	}
	var r []wDisk
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, fmt.Errorf("разбор Get-Disk: %v", err)
	}
	return r, nil
}

func (p *wPart) volume() string {
	for _, a := range p.Paths {
		if strings.HasPrefix(a, `\\?\Volume{`) {
			return strings.TrimSuffix(a, `\`)
		}
	}
	return ""
}

var letterRe = regexp.MustCompile(`^([A-Za-z]):?\\?$`)
var diskRe = regexp.MustCompile(`(?i)^(?:\\\\\.\\physicaldrive|disk)?(\d+)$`)

func targets(arg string) ([]*Part, string, error) {
	disks, err := listDisks()
	if err != nil {
		return nil, "", err
	}
	var disk *wDisk
	letter := ""
	switch {
	case arg == "":
		var usb []*wDisk
		for i := range disks {
			if disks[i].removable() && !disks[i].System {
				usb = append(usb, &disks[i])
			}
		}
		switch len(usb) {
		case 0:
			return nil, "", fmt.Errorf("USB-флешек не найдено")
		case 1:
			disk = usb[0]
		default:
			say("Найдено несколько дисков:")
			for i, d := range usb {
				say("  %d) %s", i+1, d.title())
			}
			fmt.Print("Номер: ")
			s, _ := stdin.ReadString('\n')
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil || n < 1 || n > len(usb) {
				return nil, "", fmt.Errorf("отмена")
			}
			disk = usb[n-1]
		}
	case letterRe.MatchString(arg):
		letter = strings.ToUpper(letterRe.FindStringSubmatch(arg)[1])
		for i := range disks {
			for _, p := range disks[i].Parts {
				if strings.EqualFold(p.Letter, letter) {
					disk = &disks[i]
				}
			}
		}
	case diskRe.MatchString(arg):
		n, _ := strconv.Atoi(diskRe.FindStringSubmatch(arg)[1])
		for i := range disks {
			if disks[i].Number == n {
				disk = &disks[i]
			}
		}
	default:
		return nil, "", fmt.Errorf("не понимаю %q: нужна буква диска (E:) или номер диска (2)", arg)
	}
	if disk == nil {
		return nil, "", fmt.Errorf("%s не найден", arg)
	}
	if disk.System {
		return nil, "", fmt.Errorf("диск %d — системный, отказываюсь", disk.Number)
	}
	if !disk.removable() && !*force {
		return nil, "", fmt.Errorf("диск %d не похож на флешку (%s). Если уверен — добавь -force", disk.Number, disk.Bus)
	}
	var res []*Part
	for _, p := range disk.Parts {
		if letter != "" && !strings.EqualFold(p.Letter, letter) {
			continue
		}
		vol := p.volume()
		if vol == "" { // служебный раздел без тома (MSR и т.п.)
			continue
		}
		name := fmt.Sprintf("Раздел %d", p.Number)
		if p.Letter != "" {
			name = p.Letter + ":"
		}
		info := humanSize(p.Size)
		if p.Label != "" {
			info += ", «" + p.Label + "»"
		}
		res = append(res, &Part{Name: name, Path: vol, Size: p.Size, Info: info, FSHint: p.FS})
	}
	if len(res) == 0 {
		return nil, "", fmt.Errorf("на диске %d нет томов — таблица разделов потеряна? Попробуй TestDisk", disk.Number)
	}
	return res, disk.title(), nil
}

// ---------- сырой доступ к тому ----------

func ioctl(h windows.Handle, code uint32, out []byte) error {
	var n uint32
	var p *byte
	if len(out) > 0 {
		p = &out[0]
	}
	return windows.DeviceIoControl(h, code, nil, 0, p, uint32(len(out)), &n, nil)
}

func openHandle(path string, write bool) (windows.Handle, error) {
	access := uint32(windows.GENERIC_READ)
	if write {
		access |= windows.GENERIC_WRITE
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, 0, 0)
}

func openDev(p *Part, write bool) (Dev, func(), error) {
	if p.Image {
		flag := os.O_RDONLY
		if write {
			flag = os.O_RDWR
		}
		f, err := os.OpenFile(p.Path, flag, 0)
		if err != nil {
			return nil, nil, err
		}
		r := &rawDev{f: f, size: p.Size}
		return r, func() { r.Close() }, nil
	}
	h, err := openHandle(p.Path, write)
	if err != nil {
		return nil, nil, err
	}
	if write {
		if err := ioctl(h, fsctlLockVolume, nil); err != nil {
			windows.CloseHandle(h)
			return nil, nil, fmt.Errorf("том занят (закрой открытые на нём файлы): %v", err)
		}
		ioctl(h, fsctlDismountVolume, nil)
	}
	r := &rawDev{f: os.NewFile(uintptr(h), p.Path), size: p.Size}
	return r, func() {
		if write {
			ioctl(h, fsctlUnlockVolume, nil)
		}
		r.Close()
	}, nil
}

func unmount(*Part) error { return nil }

func volumeDirty(p *Part) bool {
	h, err := openHandle(p.Path, false)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	out := make([]byte, 4)
	if ioctl(h, fsctlIsVolumeDirty, out) != nil {
		return false
	}
	return out[0]&1 != 0
}

// chkdskTarget: буква, если есть, иначе имя тома.
func chkdskTarget(p *Part) string {
	if len(p.Name) == 2 && p.Name[1] == ':' {
		return p.Name
	}
	return p.Path
}

func check(p *Part, fs string) (int, []string) {
	if strings.HasPrefix(fs, "ext") {
		return stUnsupported, []string{fs + " в Windows не проверить — запусти fixfs в Linux"}
	}
	if p.Image {
		return stUnsupported, []string{"проверка образов — только в Linux"}
	}
	var issues []string
	if volumeDirty(p) {
		issues = append(issues, "том помечен грязным: извлечён без отмонтирования")
	}
	// chkdsk без /f — только чтение. 0 — чисто, 2 — нужна очистка, 3 — ошибки.
	c := exec.Command("chkdsk", chkdskTarget(p))
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		return stUnsupported, []string{"chkdsk не запустился: " + err.Error()}
	}
	switch code {
	case 0:
	case 2:
		issues = append(issues, "chkdsk: требуется очистка (код 2)")
	default:
		issues = append(issues, fmt.Sprintf("chkdsk нашёл ошибки (код %d)", code))
	}
	if len(issues) == 0 {
		return stClean, nil
	}
	return stErrors, issues
}

func repair(p *Part, fs string) error {
	c := exec.Command("chkdsk", chkdskTarget(p), "/f", "/x")
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if *yes {
		c.Stdin = strings.NewReader(strings.Repeat("Y\r\n", 20))
	} else {
		c.Stdin = os.Stdin
	}
	err := c.Run()
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() > 1 {
		return fmt.Errorf("chkdsk: код %d", ee.ExitCode())
	} else if err != nil && !ok {
		return err
	}
	return nil
}

func restoreExt(p *Part, l *Lost) error {
	return fmt.Errorf("суперблок ext4 восстанавливается только в Linux (e2fsck -b %d -B %d)", l.Blk, l.BS)
}
