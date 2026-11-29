package cisco_iol

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"os"
	"path"
	"testing"
)

// realNvram is what IOS 15.7(3)M2 wrote on `write memory` of a blank console router on .10.
func realNvram(t *testing.T) []byte {
	t.Helper()
	f, err := os.Open("testdata/nvram-ios15.7-blank-writemem.bin.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNvramChecksumMatchesIOS(t *testing.T) {
	real := realNvram(t)
	if got, want := nvramChecksum(real), binary.BigEndian.Uint16(real[4:]); got != want {
		t.Fatalf("checksum %04x, IOS stored %04x", got, want)
	}
}

// The seed is laid out byte for byte as IOS lays out a config. IOS also keeps its own
// ecfm_ieee_mib file at 0x7F800, which a seed leaves for IOS to create.
func TestBuildNvramLaysOutAConfigAsIOSDoes(t *testing.T) {
	real := realNvram(t)
	n := binary.BigEndian.Uint32(real[16:])
	got, err := buildNvram(real[nvramHeaderLen : nvramHeaderLen+int(n)])
	if err != nil {
		t.Fatal(err)
	}
	const iosFiles = 0x7F800
	if !bytes.Equal(got[6:iosFiles], real[6:iosFiles]) || !bytes.Equal(got[:4], real[:4]) {
		t.Fatal("seed layout differs from IOS's")
	}
	if nvramChecksum(got) != binary.BigEndian.Uint16(got[4:]) {
		t.Fatal("seed checksum does not verify")
	}
}

func TestNvramSeedable(t *testing.T) {
	seed, _ := buildNvram([]byte("hostname R1\nend\n"))
	rewritten := append([]byte(nil), seed...)
	binary.BigEndian.PutUint32(rewritten[8:], 0xd5297034) // IOS moves the pointers at boot, keeps the text
	iosEmpty := make([]byte, nvramSize)
	copy(iosEmpty, []byte{0x0a, 0x00, 0x00, 0x01})
	compressed := append([]byte(nil), seed...)
	binary.BigEndian.PutUint16(compressed[2:], 2)
	for name, tc := range map[string]struct {
		nvram []byte
		want  bool
	}{
		"absent":                       {nil, true},
		"clab placeholder":             {[]byte("\n"), true},
		"IOS empty NVRAM":              {iosEmpty, true},
		"earlier seed":                 {seed, true},
		"earlier seed, booted":         {rewritten, true},
		"student write memory":         {realNvram(t), false},
		"compressed (L2 write memory)": {compressed, false},
		"other NVRAM size":             {make([]byte, 512<<10), false},
	} {
		if got := nvramSeedable(tc.nvram); got != tc.want {
			t.Errorf("%s: seedable %v, want %v", name, got, tc.want)
		}
	}
}

func seedNode(t *testing.T, console, l2 bool, bootCfg string, nvram []byte) *iol {
	t.Helper()
	n := newTestIOL(t, "172.20.15.2")
	if console {
		n.Cfg.Env = map[string]string{envConsole: "1"}
	}
	n.isL2Node = l2
	if err := os.WriteFile(path.Join(n.Cfg.LabDir, "boot_config.txt"), []byte(bootCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if nvram != nil {
		if err := os.WriteFile(n.hostNvram, nvram, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.seedNvram(); err != nil {
		t.Fatal(err)
	}
	return n
}

func startupConfig(t *testing.T, n *iol) string {
	t.Helper()
	b, err := os.ReadFile(n.hostNvram)
	if err != nil || len(b) != nvramSize || binary.BigEndian.Uint16(b) != nvramMagic {
		return ""
	}
	return string(b[nvramHeaderLen : nvramHeaderLen+int(binary.BigEndian.Uint32(b[16:]))])
}

func TestSeedNvram(t *testing.T) {
	const r1 = "hostname R1\nend\n"
	if got := startupConfig(t, seedNode(t, true, false, r1, []byte("\n"))); got != r1 {
		t.Errorf("console L3 router: startup-config %q, want the boot config", got)
	}
	if got := startupConfig(t, seedNode(t, false, false, r1, []byte("\n"))); got != "" {
		t.Errorf("SSH-mode router was seeded: %q", got)
	}
	if got := startupConfig(t, seedNode(t, true, true, r1, []byte("\n"))); got != "" {
		t.Errorf("L2 switch was seeded: %q", got)
	}
	if got := startupConfig(t, seedNode(t, true, false, "hostname R1\nline con 0\nend\n", nil)); got != "" {
		t.Errorf("a boot config beyond the hostname was seeded: %q", got)
	}
	// NVRAM wins over config.txt at boot, so a seed follows a rename.
	old, _ := buildNvram([]byte("hostname OLD\nend\n"))
	if got := startupConfig(t, seedNode(t, true, false, r1, old)); got != r1 {
		t.Errorf("an earlier seed was not refreshed: %q", got)
	}
	real := realNvram(t)
	n := seedNode(t, true, false, r1, real)
	if b, _ := os.ReadFile(n.hostNvram); !bytes.Equal(b, real) {
		t.Error("a config the student saved was overwritten")
	}
}
