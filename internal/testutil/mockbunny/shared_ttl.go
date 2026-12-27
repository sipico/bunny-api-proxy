package mockbunny

// The real API keeps one TTL for all A and AAAA records with the same name, see
// TestMeasured_SharedTTL. CNAME, TXT, MX, SRV, CAA, PTR, NS and TLSA records have
// their own. Not measured, so their own here: Redirect, PullZone, Script, SVCB
// and HTTPS.

// sharesTTL reports whether two records have one TTL.
func sharesTTL(a, b *Record) bool {
	const lastAddressType = 1 // 0 = A, 1 = AAAA
	return a.Type <= lastAddressType && b.Type <= lastAddressType && a.Name == b.Name
}

// useSharedTTL gives a new record the TTL that the existing records share with
// it, if there are any.
func (r *Record) useSharedTTL(existing []Record) {
	for i := range existing {
		if sharesTTL(r, &existing[i]) {
			r.TTL = existing[i].TTL
			return
		}
	}
}

// spreadTTL gives the TTL of an updated record to those that share it.
func (z *Zone) spreadTTL(updated Record) {
	for i := range z.Records {
		if sharesTTL(&updated, &z.Records[i]) {
			z.Records[i].TTL = updated.TTL
		}
	}
}
