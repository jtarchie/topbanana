package server

// FillExportSlots takes every export slot, as that many in-flight exports would, and returns their release.
func FillExportSlots() func() {
	for range cap(exportSlots) {
		exportSlots <- struct{}{}
	}
	return func() {
		for range cap(exportSlots) {
			<-exportSlots
		}
	}
}
