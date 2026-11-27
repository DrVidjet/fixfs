package main

// macOS: диски через diskutil (plist -> JSON через plutil), проверка
// fsck_exfat / fsck_msdos. NTFS и ext в macOS не проверить — только
// восстановление заголовка NTFS из резервной копии.

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

const (
	osName      = "darwin"
	exampleDisk = "disk4  "
	examplePart = "disk4s1"
)

func plist(args ...string) (map[string]any, error) {
	out, err := exec.Command("diskutil", append([]string{args[0], "-plist"}, args[1:]...)...).Output()
	if err != nil {
		msg := err.Error()
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			msg = strings.TrimSpace(string(ee.Stderr))
		} else if len(out) > 0 {
			msg = strings.TrimSpace(string(out))
		}
		return nil, fmt.Errorf("diskutil %s: %s", strings.Join(args, " "), msg)
	}
	c := exec.Command("plutil", "-convert", "json", "-o", "-", "-")
	c.Stdin = strings.NewReader(string(out))
	js, err := c.Output()
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(js, &m)
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }
func num(m map[string]any, k string) int64  { f, _ := m[k].(float64); return int64(f) }
func boolean(m map[string]any, k string) bool {
	b, _ := m[k].(bool)
	return b
}

func diskTitle(info map[string]any) string {
	return fmt.Sprintf("/dev/%s %s %s", str(info, "DeviceIdentifier"), humanSize(num(info, "Size")), str(info, "MediaName"))
}

func targets(arg string) ([]*Part, string, error) {
	arg = strings.TrimPrefix(strings.TrimPrefix(arg, "/dev/"), "r")
	if arg == "" {
		l, err := plist("list", "external", "physical")
		if err != nil {
			return nil, "", err
		}
		var disks []string
		for _, d := range l["WholeDisks"].([]any) {
			disks = append(disks, d.(string))
		}
		switch len(disks) {
		case 0:
			return nil, "", fmt.Errorf("USB-флешек не найдено")
		case 1:
			arg = disks[0]
		default:
			say("Найдено несколько дисков:")
			for i, d := range disks {
				info, _ := plist("info", d)
				say("  %d) %s", i+1, diskTitle(info))
			}
			fmt.Print("Номер: ")
			s, _ := stdin.ReadString('\n')
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil || n < 1 || n > len(disks) {
				return nil, "", fmt.Errorf("отмена")
			}
			arg = disks[n-1]
		}
	}
	info, err := plist("info", arg)
	if err != nil {
		return nil, "", err
	}
	whole := str(info, "ParentWholeDisk")
	if whole == "" {
		whole = arg
	}
	winfo, err := plist("info", whole)
	if err != nil {
		return nil, "", err
	}
	if boolean(winfo, "Internal") && !*force {
		return nil, "", fmt.Errorf("%s — внутренний диск. Если уверен — добавь -force", whole)
	}
	var ids []string
	if arg != whole {
		ids = []string{arg}
	} else {
		l, err := plist("list", whole)
		if err != nil {
			return nil, "", err
		}
		for _, d := range l["AllDisksAndPartitions"].([]any) {
			dm := d.(map[string]any)
			parts, _ := dm["Partitions"].([]any)
			for _, p := range parts {
				ids = append(ids, str(p.(map[string]any), "DeviceIdentifier"))
			}
		}
		if len(ids) == 0 {
			ids = []string{whole}
		}
	}
	var res []*Part
	for _, id := range ids {
		pi, err := plist("info", id)
		if err != nil {
			return nil, "", err
		}
		if sysMounts[str(pi, "MountPoint")] {
			return nil, "", fmt.Errorf("%s — системный диск, отказываюсь", whole)
		}
		in := humanSize(num(pi, "Size"))
		if v := str(pi, "VolumeName"); v != "" {
			in += ", «" + v + "»"
		}
		res = append(res, &Part{Name: "/dev/" + id, Path: "/dev/r" + id, Size: num(pi, "Size"),
			Info: in, Mounted: str(pi, "MountPoint"), FSHint: str(pi, "FilesystemType")})
	}
	return res, diskTitle(winfo), nil
}

func unmount(p *Part) error {
	if out, err := exec.Command("diskutil", "unmount", strings.Replace(p.Path, "/dev/r", "/dev/", 1)).CombinedOutput(); err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return nil
}

func check(p *Part, fs string) (int, []string) {
	var code int
	var out string
	var extra []string
	switch fs {
	case "exfat":
		code, out = run("fsck_exfat", "-n", p.Path)
		if d, c, err := openDev(p, false); err == nil {
			if exfatDirty(d) {
				extra = append(extra, "том помечен грязным: извлечён без отмонтирования")
			}
			c()
		}
	case "vfat":
		code, out = run("fsck_msdos", "-n", p.Path)
	case "ntfs":
		return stUnsupported, []string{"NTFS в macOS не проверить — запусти fixfs в Windows или Linux"}
	default:
		return stUnsupported, []string{fs + " в macOS не проверить — запусти fixfs в Linux"}
	}
	if code == 0 && len(extra) == 0 {
		return stClean, nil
	}
	return stErrors, append(extra, interesting(out)...)
}

func repair(p *Part, fs string) error {
	tool := "fsck_exfat"
	if fs == "vfat" {
		tool = "fsck_msdos"
	}
	if code, out := run(tool, "-y", p.Path); code > 1 {
		return fmt.Errorf("%s: код %d\n%s", tool, code, strings.Join(interesting(out), "\n"))
	}
	return nil
}

func restoreExt(p *Part, l *Lost) error {
	return fmt.Errorf("суперблок ext4 восстанавливается только в Linux (e2fsck -b %d -B %d)", l.Blk, l.BS)
}
