package owner

// BaselineTopologySeed returns the addresses protected from evidence eviction.
func BaselineTopologySeed() []byte {
	return []byte{0x08, 0x15, 0x26, 0x04, 0xF6, 0xEC}
}
