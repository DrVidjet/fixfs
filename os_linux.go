package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	osName      = "linux"
	exampleDisk = "/dev/sdc "
	examplePart = "/dev/sdc1"
)

// flexBool: lsblk в разных версиях отдаёт true/false или "1"/"0".
type flexBool bool

func (b *flexBool) UnmarshalJSON(d []byte) error {
	s := strings.Trim(string(d), `"`)
	*b = s == "true" || s == "1"
	return nil
}

type blk struct {
	Name     string   `json:"name"`
	Path     string   `json:"path"`
	Type     string   `json:"type"`
	Size     int64    `json:"size"`
	Tran     string   `json:"tran"`
	RM       flexBool `json:"rm"`
	Hotplug  flexBool `json:"hotplug"`
	Mounts   []string `json:"mountpoints"`
	Vendor   string   `json:"vendor"`
	Model    string   `json:"model"`
	Label    string   `json:"label"`
	FSType   string   `json:"fstype"`
	Children []blk    `json:"children"`
}

func lsblk(args ...string) ([]blk, error) {
	out, err := exec.Command("lsblk", append([]string{"-J", "-b", "-o",
		"NAME,PATH,TYPE,SIZE,TRAN,RM,HOTPLUG,MOUNTPOINTS,VENDOR,MODEL,LABEL,FSTYPE"}, args...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("lsblk: %v", err)
	}
	var r struct {
		Devs []blk `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, err
	}
	return r.Devs, nil
}

func (b *blk) title() string {
	return strings.Join(strings.Fields(fmt.Sprintf("%s %s %s %s", b.Path, humanSize(b.Size), b.Vendor, b.Model)), " ")
}

func (b *blk) mounted() string {
	for _, m := range b.Mounts {
		if m != "" {
			return m
		}
	}
	return ""
}

func (b *blk) system() bool {
	for _, m := range b.Mounts {
		if sysMounts[m] {
			return true
		}
	}
	for i := range b.Children {
		if b.Children[i].system() {
			return true
		}
	}
	return false
}

func (b *blk) usb() bool { return b.Tran == "usb" || bool(b.RM) || bool(b.Hotplug) }

func (b *blk) part() *Part {
	info := humanSize(b.Size)
	if b.Label != "" {
		info += ", «" + b.Label + "»"
	}
	return &Part{Name: b.Path, Path: b.Path, Size: b.Size, Info: info, Mounted: b.mounted(), FSHint: b.FSType}
}

func targets(arg string) ([]*Part, string, error) {
	disks, err := lsblk("-d")
	if err != nil {
		return nil, "", err
	}
	diskPath := arg
	if arg == "" {
		var usb []blk
		for _, d := range disks {
			if d.Type == "disk" && d.usb() {
				usb = append(usb, d)
			}
		}
		pick, err := choose(usb)
		if err != nil {
			return nil, "", err
		}
		diskPath = pick
	} else {
		if _, err := os.Stat(arg); err != nil {
			return nil, "", fmt.Errorf("%s не существует", arg)
		}
		// раздел -> его диск
		real, _ := filepath.EvalSymlinks(arg)
		if pk, err := exec.Command("lsblk", "-dno", "PKNAME", real).Output(); err == nil && len(bytes.TrimSpace(pk)) > 0 {
			diskPath = "/dev/" + string(bytes.TrimSpace(pk))
		} else {
			diskPath = real
		}
	}
	tree, err := lsblk(diskPath)
	if err != nil || len(tree) != 1 {
		return nil, "", fmt.Errorf("%s: не блочное устройство", diskPath)
	}
	d := &tree[0]
	if d.system() {
		return nil, "", fmt.Errorf("%s — системный диск, отказываюсь", d.Path)
	}
	if !d.usb() && !*force {
		return nil, "", fmt.Errorf("%s не похож на флешку (TRAN=%s). Если уверен — добавь -force", d.Path, d.Tran)
	}
	var parts []*Part
	if arg != "" {
		real, _ := filepath.EvalSymlinks(arg)
		for i := range d.Children {
			if d.Children[i].Path == real {
				return []*Part{d.Children[i].part()}, d.title(), nil
			}
		}
	}
	for i := range d.Children {
		if d.Children[i].Type == "part" {
			parts = append(parts, d.Children[i].part())
		}
	}
	if len(parts) == 0 {
		p := d.part()
		dev, c, err := openDev(p, false)
		if err == nil {
			found := detectFS(dev) != "" || probeLost(dev) != nil || p.FSHint != ""
			c()
			if !found {
				return nil, "", fmt.Errorf("%s: ни разделов, ни файловой системы — таблица разделов потеряна.\n    Найти и вернуть разделы: testdisk %s", d.Path, d.Path)
			}
		}
		parts = []*Part{p}
	}
	return parts, d.title(), nil
}

func choose(disks []blk) (string, error) {
	switch len(disks) {
	case 0:
		return "", fmt.Errorf("USB-флешек не найдено")
	case 1:
		return disks[0].Path, nil
	}
	say("Найдено несколько дисков:")
	for i, d := range disks {
		say("  %d) %s", i+1, d.title())
	}
	fmt.Print("Номер: ")
	s, _ := stdin.ReadString('\n')
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 1 || n > len(disks) {
		return "", fmt.Errorf("отмена")
	}
	return disks[n-1].Path, nil
}

func unmount(p *Part) error {
	if out, err := exec.Command("umount", p.Path).CombinedOutput(); err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return nil
}

func need(tool, pkg string) bool {
	if _, err := exec.LookPath(tool); err != nil {
		warn("нет %s — установи пакет %s", tool, pkg)
		return false
	}
	return true
}

func check(p *Part, fs string) (int, []string) {
	var code int
	var out string
	var extra []string
	switch fs {
	case "exfat":
		if !need("fsck.exfat", "exfatprogs") {
			return stUnsupported, []string{"проверка пропущена"}
		}
		code, out = run("fsck.exfat", "-n", p.Path)
		if d, c, err := openDev(p, false); err == nil {
			if exfatDirty(d) {
				extra = append(extra, "том помечен грязным: извлечён без отмонтирования")
			}
			c()
		}
	case "vfat":
		if !need("fsck.fat", "dosfstools") {
			return stUnsupported, []string{"проверка пропущена"}
		}
		code, out = run("fsck.fat", "-n", p.Path)
		if strings.Contains(strings.ToLower(out), "dirty bit") || strings.Contains(out, "differences between boot sector") {
			code = 1
		}
	case "ntfs":
		if !need("ntfsfix", "ntfs-3g") {
			return stUnsupported, []string{"проверка пропущена"}
		}
		code, out = run("ntfsfix", "-n", p.Path)
		if ntfsBad(out) {
			code = 1
		}
	default: // ext*
		if !need("e2fsck", "e2fsprogs") {
			return stUnsupported, []string{"проверка пропущена"}
		}
		code, out = run("e2fsck", "-fn", p.Path)
		if _, hdr := run("dumpe2fs", "-h", p.Path); strings.Contains(hdr, "needs_recovery") {
			code = 1
			extra = append(extra, "журнал не применён: извлечён без отмонтирования")
		}
	}
	if code == 0 && len(extra) == 0 {
		return stClean, nil
	}
	return stErrors, append(extra, interesting(out)...)
}

func ntfsBad(out string) bool {
	l := strings.ToLower(out)
	return strings.Contains(l, "dirty") || strings.Contains(l, "corrupt") || strings.Contains(l, "fail") ||
		strings.Contains(l, "mismatch") || strings.Contains(l, "unclean") || strings.Contains(l, "hibernat")
}

func repair(p *Part, fs string) error {
	var cmd []string
	switch fs {
	case "exfat":
		cmd = []string{"fsck.exfat", "-y", p.Path}
	case "vfat":
		cmd = []string{"fsck.fat", "-a", "-w", p.Path}
	case "ntfs":
		cmd = []string{"ntfsfix", "-d", p.Path}
	default:
		cmd = []string{"e2fsck", "-f", "-y", "-z", filepath.Join(backupDir, safeName(p.Name)+".e2undo"), p.Path}
	}
	code, out := run(cmd[0], cmd[1:]...)
	// e2fsck: 1 — исправлено; fsck.fat/exfat: 1 — исправлено
	if code > 1 {
		return fmt.Errorf("%s: код %d\n%s", cmd[0], code, strings.Join(interesting(out), "\n"))
	}
	flushBufs(p)
	return nil
}

func restoreExt(p *Part, l *Lost) error {
	if !need("e2fsck", "e2fsprogs") {
		return fmt.Errorf("нет e2fsck")
	}
	code, out := run("e2fsck", "-f", "-y", "-b", strconv.FormatInt(l.Blk, 10), "-B", strconv.FormatInt(l.BS, 10),
		"-z", filepath.Join(backupDir, safeName(p.Name)+".e2undo"), p.Path)
	if code > 1 {
		return fmt.Errorf("e2fsck: код %d\n%s", code, strings.Join(interesting(out), "\n"))
	}
	flushBufs(p)
	return nil
}

func flushBufs(p *Part) {
	if p.Image {
		return
	}
	exec.Command("blockdev", "--flushbufs", p.Path).Run()
	exec.Command("udevadm", "settle").Run()
}
