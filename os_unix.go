//go:build linux || darwin

package main

import (
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

func consoleInit()                {}
func launchedByDoubleClick() bool { return false }
func needUnmount() bool           { return true }
func syncAll()                    { syscall.Sync() }

// ensureAdmin перезапускает себя через sudo.
func ensureAdmin() {
	if os.Geteuid() == 0 {
		return
	}
	self, err := os.Executable()
	if err != nil {
		die("%v", err)
	}
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		die("нужен root (sudo не найден)")
	}
	err = syscall.Exec(sudo, append([]string{"sudo", "--", self}, os.Args[1:]...), os.Environ())
	die("sudo: %v", err)
}

func userHome() string {
	if u := os.Getenv("SUDO_USER"); u != "" {
		if uu, err := user.Lookup(u); err == nil {
			return uu.HomeDir
		}
	}
	h, _ := os.UserHomeDir()
	return h
}

func chownToUser(path string) {
	u, err := user.Lookup(os.Getenv("SUDO_USER"))
	if os.Getenv("SUDO_USER") == "" || err != nil {
		return
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	exec.Command("chown", "-R", strconv.Itoa(uid)+":"+strconv.Itoa(gid), path).Run()
}

func openDev(p *Part, write bool) (Dev, func(), error) {
	flag := os.O_RDONLY
	if write {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(p.Path, flag, 0)
	if err != nil {
		return nil, nil, err
	}
	size := p.Size
	if size <= 0 {
		if n, err := f.Seek(0, 2); err == nil {
			size = n
		}
	}
	r := &rawDev{f: f, size: size}
	return r, func() { r.Close() }, nil
}

// run запускает команду, возвращает код выхода и вывод.
func run(name string, args ...string) (int, string) {
	out, err := exec.Command(name, args...).CombinedOutput()
	code := 0
	if err != nil {
		code = -1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	}
	return code, string(out)
}

var problemRe = regexp.MustCompile(`(?i)dirty|corrupt|error|invalid|differences|unclean|mismatch|fix|recover|orphan|count wrong|unattached|not properly|wrong|bad`)

// interesting — строки вывода fsck, похожие на описание проблем.
func interesting(out string) []string {
	var r []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || !problemRe.MatchString(l) || strings.Contains(l, "0 errors") {
			continue
		}
		r = append(r, l)
		if len(r) == 8 {
			break
		}
	}
	return r
}

var sysMounts = map[string]bool{"/": true, "/boot": true, "/boot/efi": true, "/efi": true,
	"/home": true, "/usr": true, "/var": true, "[SWAP]": true, "/System/Volumes/Data": true}
