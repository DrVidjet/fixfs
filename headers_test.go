package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func tmpDev(t *testing.T, size int64) *rawDev {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "img"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	r := &rawDev{f: f, size: size}
	t.Cleanup(func() { r.Close() })
	return r
}

func put(t *testing.T, d Dev, off int64, b []byte) {
	t.Helper()
	if _, err := d.WriteAt(b, off); err != nil {
		t.Fatal(err)
	}
}

func zeroSectors(t *testing.T, d Dev, n int) { put(t, d, 0, make([]byte, n*512)) }

func exfatRegion(ss int) []byte {
	r := make([]byte, 12*ss)
	copy(r[3:], "EXFAT   ")
	r[108] = byte(map[int]int{512: 9, 4096: 12}[ss])
	binary.LittleEndian.PutUint64(r[72:], uint64(32<<20/ss)) // том 32 МиБ
	for s := 0; s < 9; s++ {
		r[s*ss+ss-2], r[s*ss+ss-1] = 0x55, 0xAA
	}
	c := exfatChecksum(r, ss)
	for i := 11 * ss; i < 12*ss; i += 4 {
		binary.LittleEndian.PutUint32(r[i:], c)
	}
	return r
}

func TestExfatRestore(t *testing.T) {
	for _, ss := range []int{512, 4096} {
		d := tmpDev(t, 64<<20)
		reg := exfatRegion(ss)
		put(t, d, 0, reg)
		put(t, d, int64(12*ss), reg)
		if fs := detectFS(d); fs != "exfat" {
			t.Fatalf("ss=%d detect=%q", ss, fs)
		}
		zeroSectors(t, d, 2)
		if detectFS(d) != "" {
			t.Fatal("после порчи ФС всё ещё видна")
		}
		l := probeLost(d)
		if l == nil || l.FS != "exfat" || l.SS != int64(ss) {
			t.Fatalf("ss=%d probe=%+v", ss, l)
		}
		if err := restoreHeader(d, l); err != nil {
			t.Fatal(err)
		}
		if got := readN(d, 0, 12*ss); !bytes.Equal(got, reg) {
			t.Fatal("загрузочная область восстановлена неверно")
		}
	}
}

func TestExfatBadBackupRefused(t *testing.T) {
	d := tmpDev(t, 64<<20)
	reg := exfatRegion(512)
	reg[200] ^= 0xFF // порча, контрольная сумма не сойдётся
	put(t, d, 12*512, reg)
	l := probeLost(d)
	if l == nil {
		t.Fatal("резервная копия не найдена")
	}
	if err := restoreHeader(d, l); err == nil {
		t.Fatal("испорченная копия не должна записываться")
	}
}

func TestExfatDirty(t *testing.T) {
	d := tmpDev(t, 1<<20)
	put(t, d, 0, exfatRegion(512))
	if exfatDirty(d) {
		t.Fatal("чистый том помечен грязным")
	}
	put(t, d, 106, []byte{2})
	if !exfatDirty(d) {
		t.Fatal("флаг dirty не замечен")
	}
}

func TestFat32Restore(t *testing.T) {
	d := tmpDev(t, 64<<20)
	bs := make([]byte, 3*512)
	copy(bs[3:], "MSWIN4.1")
	binary.LittleEndian.PutUint16(bs[11:], 512)
	copy(bs[82:], "FAT32   ")
	bs[510], bs[511] = 0x55, 0xAA
	put(t, d, 0, bs)
	put(t, d, 6*512, bs)
	if detectFS(d) != "vfat" {
		t.Fatal("FAT32 не распознана")
	}
	zeroSectors(t, d, 1)
	l := probeLost(d)
	if l == nil || l.FS != "vfat" {
		t.Fatalf("probe=%+v", l)
	}
	if err := restoreHeader(d, l); err != nil || detectFS(d) != "vfat" {
		t.Fatalf("restore: %v, detect=%q", err, detectFS(d))
	}
}

func TestNtfsRestore(t *testing.T) {
	const size = 64 << 20
	d := tmpDev(t, size)
	bs := make([]byte, 512)
	copy(bs[3:], "NTFS    ")
	binary.LittleEndian.PutUint16(bs[11:], 512)
	bs[510], bs[511] = 0x55, 0xAA
	put(t, d, size-512, bs)
	l := probeLost(d)
	if l == nil || l.FS != "ntfs" {
		t.Fatalf("probe=%+v", l)
	}
	if err := restoreHeader(d, l); err != nil || detectFS(d) != "ntfs" {
		t.Fatalf("restore: %v, detect=%q", err, detectFS(d))
	}
}

func TestExtProbe(t *testing.T) {
	d := tmpDev(t, 200<<20)
	sb := make([]byte, 1024)
	binary.LittleEndian.PutUint32(sb[24:], 2) // 4096
	binary.LittleEndian.PutUint16(sb[56:], 0xEF53)
	binary.LittleEndian.PutUint32(sb[96:], 0x40) // extents
	put(t, d, 32768*4096, sb)
	l := probeLost(d)
	if l == nil || l.FS != "ext4" || l.Blk != 32768 || l.BS != 4096 {
		t.Fatalf("probe=%+v", l)
	}
	put(t, d, 1024, sb)
	if detectFS(d) != "ext4" {
		t.Fatal("ext4 не распознана")
	}
}

func TestNothingFound(t *testing.T) {
	d := tmpDev(t, 64<<20)
	if detectFS(d) != "" || probeLost(d) != nil {
		t.Fatal("в пустом образе что-то нашлось")
	}
}

func TestUnalignedIO(t *testing.T) {
	d := tmpDev(t, 3*4096+512) // хвост короче выравнивания
	put(t, d, 4090, []byte("hello world"))
	if s := readStr(d, 4090, 11); s != "hello world" {
		t.Fatalf("%q", s)
	}
	put(t, d, 3*4096+500, []byte("tail"))
	if s := readStr(d, 3*4096+500, 4); s != "tail" {
		t.Fatalf("хвост: %q", s)
	}
	if readN(d, d.Size()-2, 4) != nil {
		t.Fatal("чтение за концом должно вернуть nil")
	}
}

// Раздел меньше тома (затёрта разметка, как с Ventoy под GPT установщика) —
// заголовок записывать нельзя.
func TestVolumeBiggerThanPartition(t *testing.T) {
	d := tmpDev(t, 16<<20)
	put(t, d, 12*512, exfatRegion(512)) // том 32 МиБ в разделе 16 МиБ
	l := probeLost(d)
	if l == nil {
		t.Fatal("резервная копия не найдена")
	}
	if err := restoreHeader(d, l); err == nil {
		t.Fatal("заголовок тома больше раздела записан")
	}
	if detectFS(d) != "" {
		t.Fatal("раздел изменён")
	}
}
