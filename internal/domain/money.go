package domain

// Money is int64 paise everywhere. There is no float near money: not in this
// package, not in refund policies, not in the database (BIGINT).

// Percent returns pct percent of amount, rounded down. Refunds round down, so the
// hotel never refunds a paisa more than the policy says. amount and pct must be
// non-negative.
func Percent(amount int64, pct int) int64 {
	return amount * int64(pct) / 100
}

// StayPrice returns the price of a stay: the sum of the nightly rates, times
// the rooms.
func StayPrice(nightly []Rate, rooms int) int64 {
	var sum int64
	for _, r := range nightly {
		sum += r.PricePaise
	}
	return sum * int64(rooms)
}
