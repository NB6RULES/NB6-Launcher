package main

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"io"
	"regexp"
	"unicode/utf16"
)

var errPackage = errors.New("this app package can't be read")

func zipEntry(path string, match func(string) bool) ([]byte, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return nil, errPackage
	}
	defer z.Close()
	for _, f := range z.File {
		if match(f.Name) && f.UncompressedSize64 < 8<<20 {
			r, err := f.Open()
			if err != nil {
				return nil, errPackage
			}
			defer r.Close()
			return io.ReadAll(r)
		}
	}
	return nil, errPackage
}

var idShape = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)+$`)

// apkPackage reads the package name out of an APK's binary manifest.
func apkPackage(path string) (id string, err error) {
	b, err := zipEntry(path, func(n string) bool { return n == "AndroidManifest.xml" })
	if err != nil {
		return "", err
	}
	defer func() {
		if recover() != nil {
			id, err = "", errPackage
		}
	}()
	u16 := func(o int) int { return int(binary.LittleEndian.Uint16(b[o:])) }
	u32 := func(o int) int { return int(binary.LittleEndian.Uint32(b[o:])) }
	var strs []string
	for at := 8; at < len(b); {
		kind, head, size := u16(at), u16(at+2), u32(at+4)
		switch kind {
		case 0x0001: // string pool
			n, flags, start := u32(at+8), u32(at+16), at+u32(at+20)
			for i := 0; i < n; i++ {
				o := start + u32(at+head+4*i)
				if flags&0x100 != 0 { // UTF-8, two lengths of one or two bytes
					skip := func() int {
						l := int(b[o])
						o++
						if l&0x80 != 0 {
							l = l&0x7f<<8 | int(b[o])
							o++
						}
						return l
					}
					skip()
					l := skip()
					strs = append(strs, string(b[o:o+l]))
				} else {
					l := u16(o)
					o += 2
					if l&0x8000 != 0 {
						l = l&0x7fff<<16 | u16(o)
						o += 2
					}
					c := make([]uint16, l)
					for j := range c {
						c[j] = uint16(u16(o + 2*j))
					}
					strs = append(strs, string(utf16.Decode(c)))
				}
			}
		case 0x0102: // first element: <manifest>
			ext := at + head
			attrs, step, n := ext+u16(ext+8), u16(ext+10), u16(ext+12)
			for i := 0; i < n; i++ {
				a := attrs + i*step
				if strs[u32(a+4)] == "package" {
					if v := strs[u32(a+8)]; idShape.MatchString(v) {
						return v, nil
					}
				}
			}
			return "", errPackage
		}
		if size <= 0 {
			break
		}
		at += size
	}
	return "", errPackage
}

var (
	infoPlist = regexp.MustCompile(`^Payload/[^/]+\.app/Info\.plist$`)
	xmlBundle = regexp.MustCompile(`<key>CFBundleIdentifier</key>\s*<string>([^<]+)</string>`)
)

// ipaBundle reads the bundle identifier out of an IPA, from an XML or a binary property list.
func ipaBundle(path string) (id string, err error) {
	b, err := zipEntry(path, infoPlist.MatchString)
	if err != nil {
		return "", err
	}
	defer func() {
		if recover() != nil {
			id, err = "", errPackage
		}
	}()
	if m := xmlBundle.FindSubmatch(b); m != nil {
		id = string(m[1])
	} else if string(b[:8]) == "bplist00" {
		id = plistString(b, "CFBundleIdentifier")
	}
	if !idShape.MatchString(id) {
		return "", errPackage
	}
	return id, nil
}

func plistString(b []byte, key string) string {
	num := func(o, n int) (v int) {
		for _, c := range b[o : o+n] {
			v = v<<8 | int(c)
		}
		return
	}
	t := len(b) - 32
	offSize, refSize, top, table := int(b[t+6]), int(b[t+7]), num(t+16, 8), num(t+24, 8)
	at := func(ref int) int { return num(table+ref*offSize, offSize) }
	count := func(o int) (n, start int) {
		if n = int(b[o] & 15); n < 15 {
			return n, o + 1
		}
		w := 1 << (b[o+1] & 15)
		return num(o+2, w), o + 2 + w
	}
	text := func(ref int) string {
		o := at(ref)
		n, s := count(o)
		switch b[o] >> 4 {
		case 5:
			return string(b[s : s+n])
		case 6:
			c := make([]uint16, n)
			for i := range c {
				c[i] = uint16(num(s+2*i, 2))
			}
			return string(utf16.Decode(c))
		}
		return ""
	}
	n, s := count(at(top))
	for i := 0; i < n; i++ {
		if text(num(s+i*refSize, refSize)) == key {
			return text(num(s+(n+i)*refSize, refSize))
		}
	}
	return ""
}
