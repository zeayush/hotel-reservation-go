package domain

// Money is int64 paise everywhere. There is no float near money: not in this
// package, not in refund policies, not in the database (BIGINT).

// Percent returns pct percent of amount, rounded down. Refunds round down, so the
// hotel never refunds a paisa more than the policy says. amount and pct must be
// non-negative.
func Percent(amount int64, pct int) int64 {
	return amount * int64(pct) / 100
}

// StayPrice returns the price of a stay: price per night × nights × rooms.
func StayPrice(pricePerNight int64, nights, rooms int) int64 {
	return pricePerNight * int64(nights) * int64(rooms)
}
