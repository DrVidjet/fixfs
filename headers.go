package main

// Распознавание ФС по сигнатурам и восстановление убитого начала ФС
// из резервной копии, которую каждая ФС держит сама:
//   exFAT — сектора 12..23 (копия загрузочной области 0..11)
//   FAT32 — сектора 6..8   (копия boot + FSInfo)
//   NTFS  — последний сектор раздела
//   ext*  — суперблок в группе 1 (чинит e2fsck -b, только Linux)
// Логика чисто байтовая и одинакова для всех ОС.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// Dev — «сырое» устройство или файл-образ.
type Dev interface {
	io.ReaderAt
	io.WriterAt
	Size() int64
}

func readN(d Dev, off int64, n int) []byte {
	if off < 0 || off+int64(n) > d.Size() {
		return nil
	}
	b := make([]byte, n)
	if _, err := d.ReadAt(b, off); err != nil {
		return nil
	}
	return b
}

func readStr(d Dev, off int64, n int) string { return string(readN(d, off, n)) }

func le16(d Dev, off int64) uint16 {
	b := readN(d, off, 2)
	if b == nil {
		return 0
	}
	return binary.LittleEndian.Uint16(b)
}

func le32(d Dev, off int64) uint32 {
	b := readN(d, off, 4)
	if b == nil {
		return 0
	}
	return binary.LittleEndian.Uint32(b)
}

// detectFS: exfat, ntfs, vfat, ext2/3/4 или "".
func detectFS(d Dev) string {
	switch {
	case readStr(d, 3, 8) == "EXFAT   ":
		return "exfat"
	case readStr(d, 3, 8) == "NTFS    ":
		return "ntfs"
	}
	if s := readStr(d, 510, 2); s == "\x55\xaa" {
		if readStr(d, 82, 5) == "FAT32" || readStr(d, 54, 5) == "FAT12" || readStr(d, 54, 5) == "FAT16" {
			return "vfat"
		}
	}
	if le16(d, 1024+56) == 0xEF53 {
		compat, incompat := le32(d, 1024+92), le32(d, 1024+96)
		switch {
		case incompat&(0x40|0x80|0x200) != 0: // extents | 64bit | flex_bg
			return "ext4"
		case compat&0x4 != 0: // has_journal
			return "ext3"
		default:
			return "ext2"
		}
	}
	return ""
}

// Lost — найденная резервная копия заголовка ФС, у которой затёрто начало.
type Lost struct {
	FS      string
	SS      int64 // размер сектора ФС
	Blk, BS int64 // ext: номер блока резервного суперблока и размер блока
}

func (l *Lost) String() string { return l.FS }

func probeLost(d Dev) *Lost {
	size := d.Size()
	for _, ss := range []int64{512, 4096} {
		if readStr(d, 12*ss+3, 8) == "EXFAT   " && int64(1)<<uint(le16(d, 12*ss+108)&0xff) == ss {
			return &Lost{FS: "exfat", SS: ss}
		}
		if readStr(d, 6*ss+82, 8) == "FAT32   " && int64(le16(d, 6*ss+11)) == ss {
			return &Lost{FS: "vfat", SS: ss}
		}
		if size > ss && readStr(d, size-ss+3, 8) == "NTFS    " && int64(le16(d, size-ss+11)) == ss {
			return &Lost{FS: "ntfs", SS: ss}
		}
	}
	for _, c := range []struct{ bs, blk int64 }{{4096, 32768}, {1024, 8193}, {2048, 16384}} {
		off := c.blk * c.bs
		if le16(d, off+56) == 0xEF53 && int64(1024)<<le32(d, off+24) == c.bs {
			return &Lost{FS: "ext4", Blk: c.blk, BS: c.bs}
		}
	}
	return nil
}

func exfatChecksum(region []byte, ss int) uint32 {
	var c uint32
	for i, b := range region[:11*ss] {
		if i == 106 || i == 107 || i == 112 {
			continue
		}
		c = (c>>1 | c<<31) + uint32(b)
	}
	return c
}

// restoreHeader копирует резервную копию заголовка на место (кроме ext — там e2fsck).
func restoreHeader(d Dev, l *Lost) error {
	var src, n int64
	switch l.FS {
	case "exfat":
		src, n = 12*l.SS, 12*l.SS
		bak := readN(d, src, int(n))
		if bak == nil {
			return errors.New("не читается резервная область exFAT")
		}
		if exfatChecksum(bak, int(l.SS)) != binary.LittleEndian.Uint32(bak[11*l.SS:]) {
			return errors.New("резервная копия exFAT тоже повреждена (не сходится контрольная сумма)")
		}
	case "vfat":
		src, n = 6*l.SS, 3*l.SS
	case "ntfs":
		src, n = d.Size()-l.SS, l.SS
	default:
		return fmt.Errorf("%s: восстановление заголовка здесь не поддерживается", l.FS)
	}
	b := readN(d, src, int(n))
	if b == nil {
		return errors.New("не читается резервная копия")
	}
	if vs := volumeBytes(l.FS, b); vs > d.Size() {
		return fmt.Errorf("ФС по своему заголовку (%s) больше раздела (%s) — испорчена таблица разделов, "+
			"восстанавливать заголовок нельзя. Верни разметку (testdisk)", humanSize(vs), humanSize(d.Size()))
	}
	if _, err := d.WriteAt(b, 0); err != nil {
		return err
	}
	// сырые устройства (macOS /dev/rdisk) пишут без кэша и fsync не умеют
	if s, ok := d.(interface{ Sync() error }); ok {
		_ = s.Sync()
	}
	return nil
}

// volumeBytes — размер тома по его загрузочному сектору.
func volumeBytes(fs string, bs []byte) int64 {
	switch fs {
	case "exfat":
		return int64(binary.LittleEndian.Uint64(bs[72:])) << bs[108]
	case "vfat":
		return int64(binary.LittleEndian.Uint32(bs[32:])) * int64(binary.LittleEndian.Uint16(bs[11:]))
	case "ntfs":
		return int64(binary.LittleEndian.Uint64(bs[40:])) * int64(binary.LittleEndian.Uint16(bs[11:]))
	}
	return 0
}

// exfatDirty — флаг VolumeDirty (ставится при монтировании, снимается при
// корректном отключении). fsck.exfat -n о нём молчит.
func exfatDirty(d Dev) bool {
	b := readN(d, 106, 1)
	return b != nil && b[0]&2 != 0
}

// ---------- выровненный доступ к файлу/устройству ----------

// rawDev выравнивает чтение/запись по 4 КиБ: Windows и macOS (rdisk)
// не принимают невыровненный ввод-вывод на устройствах.
type rawDev struct {
	f    *os.File
	size int64
}

const align = 4096

func (r *rawDev) Size() int64 { return r.size }

func (r *rawDev) span(off int64, n int) (int64, []byte) {
	start := off / align * align
	end := (off + int64(n) + align - 1) / align * align
	return start, make([]byte, end-start)
}

func (r *rawDev) readFull(buf []byte, off int64) error {
	// хвост устройства может быть короче выравнивания — дочитываем сколько есть
	if lim := r.size - off; lim < int64(len(buf)) && lim%512 == 0 {
		buf = buf[:lim]
	}
	_, err := r.f.ReadAt(buf, off)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return err
}

func (r *rawDev) ReadAt(p []byte, off int64) (int, error) {
	start, buf := r.span(off, len(p))
	if err := r.readFull(buf, start); err != nil {
		return 0, err
	}
	return copy(p, buf[off-start:]), nil
}

func (r *rawDev) WriteAt(p []byte, off int64) (int, error) {
	start, buf := r.span(off, len(p))
	if err := r.readFull(buf, start); err != nil {
		return 0, err
	}
	copy(buf[off-start:], p)
	if lim := r.size - start; lim < int64(len(buf)) {
		buf = buf[:lim]
	}
	if _, err := r.f.WriteAt(buf, start); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (r *rawDev) Sync() error  { return r.f.Sync() }
func (r *rawDev) Close() error { return r.f.Close() }

// saveEdges сохраняет первые и последние 4 МиБ — откат заголовков.
func saveEdges(d Dev, dir, name string) error {
	const edge = 4 << 20
	size := d.Size()
	head := min(int64(edge), size)
	b := readN(d, 0, int(head))
	if b == nil {
		return errors.New("не читается начало устройства")
	}
	if err := os.WriteFile(dir+string(os.PathSeparator)+name+".head", b, 0o644); err != nil {
		return err
	}
	note := fmt.Sprintf("%s: размер %d; %s.head -> смещение 0", name, size, name)
	if size > 2*edge {
		if t := readN(d, size-edge, edge); t != nil {
			if err := os.WriteFile(dir+string(os.PathSeparator)+name+".tail", t, 0o644); err != nil {
				return err
			}
			note += fmt.Sprintf(", %s.tail -> смещение %d", name, size-edge)
		}
	}
	f, err := os.OpenFile(dir+string(os.PathSeparator)+"README.txt", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, note)
	return err
}
