package cisco_iol

import (
	"encoding/binary"
	"fmt"
	"os"
	"path"
	"regexp"

	"github.com/charmbracelet/log"
)

// NTG-553: an L3 IOL with no startup-config runs AutoInstall (BOOTP/DHCP on every interface for
// ~43 s) before IOS is usable: ready at 61.8 s, against 16.6 s with any startup-config in NVRAM.
// A console router's boot config is only its hostname, so the node is seeded with that same text
// as its startup-config before the container starts. IOS reads NVRAM instead of config.txt when
// NVRAM holds a config, so the seed must be exactly the boot config, and a seed is rewritten on
// every create so a renamed node gets its new hostname. A config the student saved is never touched.
const (
	// The image runs IOL with -n 1024 (KiB).
	nvramSize = 1 << 20
	// IOS sums the first 512 KiB (its "524288 bytes" of NVRAM) for the header checksum.
	nvramChecksumWindow = 512 << 10
	nvramHeaderLen      = 36
	nvramMagic          = 0xABCD
	nvramFormatPlain    = 1
	nvramPrivateMagic   = 0xFEDC
	// IOS rewrites the header's pointers at boot, keeping the config; this base only has to be consistent.
	nvramBase = 0xddb77010
	// Read by IOS 15.7 as its version word; IOS does not check it (0x1100 booted the same).
	nvramVersion = 0x0f07
)

// envFactoryBlank (NTG-554) marks a router in a lab that teaches first boot: no seed, and the image's
// iol-console.py does not answer the setup dialog. Elysia sets it on console L3 routers only.
const envFactoryBlank = "CLAB_IOL_FACTORY_BLANK"

// seedConfigRE matches a startup-config that only names the router: what a seed holds, also after
// IOS rewrote the header at boot. `write memory` always writes the full config, so no saved config matches.
var seedConfigRE = regexp.MustCompile(`^(\s*!)*\s*hostname \S+\s*(!\s*)*end\s*$`)

// buildNvram renders cfg as an IOL NVRAM image: header, startup-config text, an empty private-config
// block, and the ones'-complement checksum over the first 512 KiB (checksum field read as zero).
func buildNvram(cfg []byte) ([]byte, error) {
	priv := []byte("\nend\n")
	privAt := (nvramHeaderLen+len(cfg)+3)/4*4 + 4
	if privAt+16+len(priv) > nvramChecksumWindow/2 {
		return nil, fmt.Errorf("config of %d bytes is too large to seed", len(cfg))
	}
	b := make([]byte, nvramSize)
	be := binary.BigEndian
	be.PutUint16(b[0:], nvramMagic)
	be.PutUint16(b[2:], nvramFormatPlain)
	be.PutUint16(b[6:], nvramVersion)
	be.PutUint32(b[8:], nvramBase+nvramHeaderLen)
	be.PutUint32(b[12:], nvramBase+nvramHeaderLen+uint32(len(cfg)))
	be.PutUint32(b[16:], uint32(len(cfg)))
	copy(b[nvramHeaderLen:], cfg)
	be.PutUint16(b[privAt:], nvramPrivateMagic)
	be.PutUint16(b[privAt+2:], nvramFormatPlain)
	be.PutUint32(b[privAt+4:], nvramBase+uint32(privAt)+16)
	be.PutUint32(b[privAt+8:], nvramBase+uint32(privAt)+16+uint32(len(priv)))
	be.PutUint32(b[privAt+12:], uint32(len(priv)))
	copy(b[privAt+16:], priv)
	be.PutUint16(b[4:], nvramChecksum(b))
	return b, nil
}

func nvramChecksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i < nvramChecksumWindow; i += 2 {
		if i == 4 {
			continue
		}
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	for sum>>16 != 0 {
		sum = sum&0xFFFF + sum>>16
	}
	return ^uint16(sum)
}

// nvramSeedable is true when the NVRAM holds no config a student saved: absent, clab's one-byte
// placeholder, the empty NVRAM IOS writes on a blank boot (no 0xABCD magic), or an earlier seed.
func nvramSeedable(b []byte) bool {
	if len(b) <= 1 {
		return true
	}
	if len(b) != nvramSize {
		return false
	}
	be := binary.BigEndian
	if be.Uint16(b[0:]) != nvramMagic {
		return true
	}
	if be.Uint16(b[2:]) != nvramFormatPlain {
		return false
	}
	n := int(be.Uint32(b[16:]))
	if n == 0 {
		return true
	}
	if nvramHeaderLen+n > len(b) {
		return false
	}
	return seedConfigRE.Match(b[nvramHeaderLen : nvramHeaderLen+n])
}

// seedNvram writes the boot config as the startup-config of a console L3 router whose NVRAM holds
// nothing the student saved. Called once the boot config is written, before the container starts.
func (n *iol) seedNvram() error {
	if !n.consoleMode() || n.isL2Node {
		return nil
	}
	cur, err := os.ReadFile(n.hostNvram)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if !nvramSeedable(cur) {
		return nil
	}
	if n.Cfg.Env[envFactoryBlank] == "1" {
		// NTG-554: a lab that teaches first boot. An earlier seed would skip the setup dialog, so it
		// goes back to clab's one-byte placeholder; the image leaves the dialog for the student.
		if len(cur) <= 1 {
			return nil
		}
		log.Info("Cleared the NVRAM seed of a factory-blank router", "node", n.Cfg.ShortName)
		return os.WriteFile(n.hostNvram, []byte("\n"), 0o666)
	}
	cfg, err := os.ReadFile(path.Join(n.Cfg.LabDir, "boot_config.txt"))
	if err != nil {
		return err
	}
	if !seedConfigRE.Match(cfg) {
		// Only a hostname-only boot config makes a seed the next create can recognise as one.
		return nil
	}
	img, err := buildNvram(cfg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(n.hostNvram, img, 0o666); err != nil {
		return err
	}
	log.Info("Seeded IOL NVRAM with the boot config", "node", n.Cfg.ShortName)
	return nil
}
