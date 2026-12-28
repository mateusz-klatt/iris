package gitinfo

// IndexID names one generation of an index file (ADR 018): the file, its size, modification and
// change times, and its last 32 bytes. File is the device and inode or, on Windows, the volume and
// the file's number there, which has 128 bits where the file system has that many. A published index
// ends with a checksum of its content, so two generations with different content differ in Tail even
// when the other fields are equal. The hook reads it before the first read of a reduced snapshot and
// after the last; equal means both reads saw one generation. The breaker names by it an index that
// lists no submodule.
//
// What it cannot tell: with index.skipHash the checksum is zeros, and only the other fields
// remain. A replacement that restores all of them within one clock tick is then not seen, and
// neither is an in-place rewrite within one tick that keeps the size.
type IndexID struct {
	File              string
	Size              int64
	Modified, Changed int64
	Tail              [32]byte
}
