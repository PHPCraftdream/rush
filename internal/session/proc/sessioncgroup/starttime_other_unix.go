//go:build !windows && !linux && !darwin

package sessioncgroup

// startTimeToken has no implementation on this platform (BSD, ...). Always
// reports unavailable, which keeps the leader branch of
// verifyGroupStillPlausibleOutcome on its group-leader-check-only fallback --
// and, since groupMemberPIDs has no implementation either, RegisterChildGroup
// can record no member witnesses, so a registered group whose leader has been
// reaped is left RETAINED, unsignalled (the conservative "inconclusive, do not
// kill" direction).
func startTimeToken(pid int) (string, bool) {
	return "", false
}

// groupMemberPIDs has no implementation on this platform: no members, which
// the sweep treats as "identity unverifiable -- do not kill".
func groupMemberPIDs(pgid int) []int {
	_ = pgid
	return nil
}
