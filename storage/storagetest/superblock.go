// Package storagetest fakes the parts of an ext4 image that hvmd reads
// itself, for tests that run mkfs.ext4 and resize2fs through run.Fake.
package storagetest

import (
	"encoding/binary"
	"os"
)

// WriteSuperblock writes an ext4 superblock at offset 1024 of the file at
// path describing a 64-bit filesystem of size bytes in 4 KiB blocks, as
// mkfs.ext4 or resize2fs would leave it. The rest of the file is untouched.
func WriteSuperblock(path string, size int64) error {
	sb := make([]byte, 1024)
	blocks := uint64(size) / 4096
	binary.LittleEndian.PutUint32(sb[0x04:], uint32(blocks))      // s_blocks_count_lo
	binary.LittleEndian.PutUint32(sb[0x18:], 2)                   // s_log_block_size: 1024 << 2
	binary.LittleEndian.PutUint16(sb[0x38:], 0xEF53)              // s_magic
	binary.LittleEndian.PutUint32(sb[0x60:], 0x80)                // s_feature_incompat: 64bit
	binary.LittleEndian.PutUint32(sb[0x150:], uint32(blocks>>32)) // s_blocks_count_hi
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(sb, 1024); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
