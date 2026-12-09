package importer

// RecordCount returns the count checked against MaxRecords, including nested
// content versions. Importers can use it to size their batches.
func (b Batch) RecordCount() int {
	n := len(b.Entities) + len(b.Channels) + len(b.Memberships) + len(b.Aliases) + len(b.Comments) + len(b.Reactions) + len(b.Favorites) +
		len(b.LegacyReading) + len(b.Deletes)
	for _, c := range b.Contents {
		n += 1 + len(c.Versions)
	}
	return n
}
