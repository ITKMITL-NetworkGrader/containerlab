import struct, sys
def nvram(config, private=b'\nend\n', size=1 << 20, version=0x0f07, base=0xddb77010):
    """IOL NVRAM: 36-byte header, startup-config text at 36, private-config block after it,
    16-bit ones-complement checksum over the whole image (field at 4 zeroed while summing)."""
    b = bytearray(size)
    L = len(config)
    struct.pack_into('>HHHHIII', b, 0, 0xABCD, 1, 0, version, base + 36, base + 36 + L, L)
    b[36:36 + L] = config
    p = ((36 + L + 3) // 4) * 4 + 4
    struct.pack_into('>HHIII', b, p, 0xFEDC, 1, base + p + 16, base + p + 16 + len(private), len(private))
    b[p + 16:p + 16 + len(private)] = private
    s = sum(struct.unpack('>%dH' % (size // 2), bytes(b)))
    while s >> 16: s = (s & 0xFFFF) + (s >> 16)
    struct.pack_into('>H', b, 4, ~s & 0xFFFF)
    return bytes(b)
if __name__ == '__main__':
    raw = open(sys.argv[1], 'rb').read(); real = raw[raw.index(b'\n') + 1:]
    n = struct.unpack('>I', real[16:20])[0]
    rebuilt = nvram(real[36:36 + n])
    print('rebuilt equals real NVRAM:', rebuilt == real)
