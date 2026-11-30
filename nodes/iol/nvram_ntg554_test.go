package cisco_iol

import (
	"bytes"
	"os"
	"path"
	"testing"
)

func TestFactoryBlankRouterBootsWithoutASeed(t *testing.T) {
	seed, _ := buildNvram([]byte("hostname R1\nend\n"))
	iosEmpty := make([]byte, nvramSize)
	copy(iosEmpty, []byte{0x0a, 0x00, 0x00, 0x01})
	student := realNvram(t)
	for name, tc := range map[string]struct {
		bootCfg  string
		in, want []byte
	}{
		"new router":                {"end\n", []byte("\n"), []byte("\n")},
		"new router, hostname cfg":  {"hostname R1\nend\n", []byte("\n"), []byte("\n")},
		"seeded before the toggle":  {"end\n", seed, []byte("\n")},
		"IOS empty NVRAM":           {"end\n", iosEmpty, []byte("\n")},
		"student write memory kept": {"end\n", student, student},
	} {
		n := newTestIOL(t, "172.20.15.2")
		n.Cfg.Env = map[string]string{envConsole: "1", envFactoryBlank: "1"}
		if err := os.WriteFile(path.Join(n.Cfg.LabDir, "boot_config.txt"), []byte(tc.bootCfg), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(n.hostNvram, tc.in, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := n.seedNvram(); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(n.hostNvram); !bytes.Equal(got, tc.want) {
			t.Errorf("%s: NVRAM is %d bytes, want %d", name, len(got), len(tc.want))
		}
	}
	// Without the flag the NTG-553 seed is unchanged.
	if got := startupConfig(t, seedNode(t, true, false, "hostname R1\nend\n", []byte("\n"))); got != "hostname R1\nend\n" {
		t.Errorf("unflagged router: startup-config %q, want the seed", got)
	}
}
