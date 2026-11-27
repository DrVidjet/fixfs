// fixfs — проверка и починка ФС на флешке после небезопасного извлечения.
// exFAT, NTFS, FAT12/16/32, ext2/3/4. Linux, Windows, macOS.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var version = "dev"

const (
	cR = "\x1b[31m"
	cG = "\x1b[32m"
	cY = "\x1b[33m"
	cB = "\x1b[1m"
	c0 = "\x1b[0m"
)

func say(f string, a ...any) { fmt.Printf(f+"\n", a...) }
func ok(f string, a ...any)  { fmt.Printf("  "+cG+"✔"+c0+" "+f+"\n", a...) }
func warn(f string, a ...any) {
	fmt.Printf("  "+cY+"!"+c0+" "+f+"\n", a...)
}
func bad(f string, a ...any) { fmt.Printf("  "+cR+"✘"+c0+" "+f+"\n", a...) }

func die(f string, a ...any) {
	fmt.Fprintf(os.Stderr, cR+f+c0+"\n", a...)
	pause()
	os.Exit(2)
}

var (
	checkOnly = flag.Bool("n", false, "только проверить, ничего не писать")
	yes       = flag.Bool("y", false, "чинить без вопросов")
	force     = flag.Bool("force", false, "разрешить не-USB / несъёмный диск")
	showVer   = flag.Bool("version", false, "версия")
	pauseEnd  = flag.Bool("pause", false, "ждать Enter в конце (для окна, открытого двойным кликом)")
)

var stdin = bufio.NewReader(os.Stdin)

func ask(q string) bool {
	if *yes {
		return true
	}
	fmt.Printf("  %s [y/N] ", q)
	s, _ := stdin.ReadString('\n')
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(s, "y") || strings.HasPrefix(s, "д")
}

func pause() {
	if *pauseEnd || launchedByDoubleClick() {
		fmt.Print("\nНажмите Enter для выхода...")
		stdin.ReadString('\n')
	}
}

// Part — раздел (или образ), который проверяем.
type Part struct {
	Name    string // для вывода
	Path    string // что открывать для сырого доступа и отдавать fsck/chkdsk
	Size    int64
	Info    string // размер, метка — для заголовка
	Mounted string // точка монтирования (Linux/macOS)
	Image   bool
	FSHint  string // тип ФС, как его видит ОС (для неподдерживаемых)
}

// ---------- резервные копии ----------

var backupDir string

func backup(p *Part, d Dev) {
	if backupDir == "" {
		home := userHome()
		base := filepath.Join(home, "fixfs-backups")
		if err := os.MkdirAll(base, 0o755); err != nil {
			die("не создать папку бэкапа: %v", err)
		}
		var err error
		if backupDir, err = os.MkdirTemp(base, time.Now().Format("20060102-150405")+"-*"); err != nil {
			die("не создать папку бэкапа: %v", err)
		}
		os.Chmod(backupDir, 0o755)
	}
	if err := saveEdges(d, backupDir, safeName(p.Name)); err != nil {
		warn("бэкап заголовков не удался: %v", err)
	}
}

func safeName(s string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", ":", "", "?", "", "{", "", "}", "")
	return strings.Trim(r.Replace(s), "_.")
}

// ---------- один раздел ----------

var failed bool

func supported(fs string) bool {
	switch fs {
	case "exfat", "vfat", "ntfs", "ext2", "ext3", "ext4":
		return true
	}
	return false
}

func fsTitle(fs string) string {
	switch fs {
	case "vfat":
		return "FAT"
	case "exfat":
		return "exFAT"
	case "ntfs":
		return "NTFS"
	}
	return fs
}

func doPart(p *Part) {
	d, closeDev, err := openDev(p, false)
	if err != nil {
		say("%s%s%s", cB, p.Name, c0)
		bad("не открыть: %v", err)
		failed = true
		return
	}
	fs := detectFS(d)
	var lost *Lost
	if fs == "" {
		lost = probeLost(d)
	}
	closeDev()

	title := cB + p.Name + c0
	var extra []string
	if p.Info != "" {
		extra = append(extra, p.Info)
	}
	if fs != "" {
		extra = append(extra, fsTitle(fs))
	} else if p.FSHint != "" {
		extra = append(extra, p.FSHint)
	}
	if len(extra) > 0 {
		title += " (" + strings.Join(extra, ", ") + ")"
	}
	say("%s", title)

	if fs == "" {
		if lost == nil {
			if p.FSHint != "" && !strings.EqualFold(p.FSHint, "raw") {
				warn("%s — не поддерживается, пропускаю", p.FSHint)
			} else {
				warn("файловая система не найдена (и резервной копии заголовка нет) — пропускаю")
			}
			return
		}
		bad("начало ФС %s затёрто, есть резервная копия заголовка", fsTitle(lost.FS))
		if *checkOnly {
			failed = true
			return
		}
		if !ask("Восстановить " + fsTitle(lost.FS) + " из резервной копии?") {
			failed = true
			return
		}
		if err := restore(p, lost); err != nil {
			bad("не удалось: %v", err)
			failed = true
			return
		}
		d, closeDev, err = openDev(p, false)
		if err == nil {
			fs = detectFS(d)
			closeDev()
		}
		if fs == "" {
			bad("не помогло — попробуй testdisk / photorec")
			failed = true
			return
		}
		ok("заголовок восстановлен (%s)", fsTitle(fs))
	}

	if !supported(fs) {
		warn("%s — не поддерживается, пропускаю", fs)
		return
	}

	if p.Mounted != "" && needUnmount() {
		if *checkOnly {
			warn("смонтирован в %s — проверка без отмонтирования невозможна", p.Mounted)
			return
		}
		if !ask("Смонтирован в " + p.Mounted + ". Отмонтировать?") {
			warn("пропущен")
			return
		}
		if err := unmount(p); err != nil {
			bad("не отмонтировался: %v", err)
			failed = true
			return
		}
		p.Mounted = ""
	}

	st, details := check(p, fs)
	switch st {
	case stClean:
		ok("ошибок нет")
		return
	case stUnsupported:
		warn("%s", strings.Join(details, "; "))
		return
	}
	bad("есть ошибки:")
	for _, l := range details {
		say("      %s", l)
	}
	if *checkOnly {
		failed = true
		return
	}
	if !ask("Исправить?") {
		failed = true
		return
	}
	if d, c, err := openDev(p, false); err == nil {
		backup(p, d)
		c()
	}
	if err := repair(p, fs); err != nil {
		warn("починка: %v", err)
	}
	if st, details = check(p, fs); st == stClean {
		ok("исправлено")
		return
	}
	bad("после починки остались ошибки")
	for _, l := range details {
		say("      %s", l)
	}
	if fs == "ntfs" && osName == "linux" {
		warn("ntfsfix чинит только базовое — полную проверку делает chkdsk /f в Windows (или fixfs.exe)")
	}
	failed = true
}

func restore(p *Part, l *Lost) error {
	if l.FS == "ext4" {
		d, c, err := openDev(p, false)
		if err != nil {
			return err
		}
		backup(p, d)
		c()
		return restoreExt(p, l)
	}
	d, c, err := openDev(p, true)
	if err != nil {
		return err
	}
	defer c()
	backup(p, d)
	return restoreHeader(d, l)
}

const (
	stClean = iota
	stErrors
	stUnsupported
)

// ---------- main ----------

func main() {
	consoleInit()
	flag.Usage = func() {
		o := flag.CommandLine.Output()
		fmt.Fprintf(o, "fixfs %s — проверка и починка ФС флешки (exFAT, NTFS, FAT, ext4)\n\n", version)
		fmt.Fprintf(o, "  fixfs            найти USB-диски и выбрать\n")
		fmt.Fprintf(o, "  fixfs %s   все разделы флешки\n", exampleDisk)
		fmt.Fprintf(o, "  fixfs %s  один раздел (или файл-образ)\n\n", examplePart)
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVer {
		say("fixfs %s", version)
		return
	}
	if flag.NArg() > 1 {
		flag.Usage()
		os.Exit(2)
	}
	target := flag.Arg(0)

	var parts []*Part
	if st, err := os.Stat(target); target != "" && err == nil && st.Mode().IsRegular() {
		parts = []*Part{{Name: target, Path: target, Size: st.Size(), Image: true}}
	} else {
		ensureAdmin()
		var title string
		var err error
		parts, title, err = targets(target)
		if err != nil {
			die("%v", err)
		}
		say("Диск: %s", title)
	}
	for _, p := range parts {
		doPart(p)
	}
	syncAll()
	if backupDir != "" {
		chownToUser(filepath.Dir(backupDir))
		say("Резервные копии заголовков: %s", backupDir)
	}
	if failed {
		say("%sЕсть нерешённые проблемы (см. выше).%s", cY, c0)
		pause()
		os.Exit(1)
	}
	say("%sГотово.%s", cG, c0)
	pause()
}

func humanSize(n int64) string {
	f := float64(n)
	for _, u := range []string{"Б", "К", "М", "Г", "Т"} {
		if f < 1000 || u == "Т" {
			if f < 10 && u != "Б" {
				return fmt.Sprintf("%.1f%s", f, u)
			}
			return fmt.Sprintf("%.0f%s", f, u)
		}
		f /= 1024
	}
	return ""
}
