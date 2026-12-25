package helps

func (r *UsageReporter) LeavesTheReportToOthers() {
	if r != nil && r.reported != nil {
		r.reported()
	}
}
