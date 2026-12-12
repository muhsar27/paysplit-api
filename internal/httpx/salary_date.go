package httpx

import "time"

var lagosLoc = func() *time.Location {
	loc, err := time.LoadLocation("Africa/Lagos")
	if err != nil {
		return time.FixedZone("WAT", 3600)
	}
	return loc
}()

// NextExpectedSalaryDate computes the next expected monthly salary date in Africa/Lagos,
// clamping day 29..31 to the last calendar day of shorter months (FR-08, Brief §9).
func NextExpectedSalaryDate(now time.Time, day int) string {
	local := now.In(lagosLoc)
	y, m, d := local.Year(), local.Month(), local.Day()

	candidate := clampDay(y, m, day)
	if candidate < d {
		nextMonth := time.Date(y, m, 1, 0, 0, 0, 0, lagosLoc).AddDate(0, 1, 0)
		y, m = nextMonth.Year(), nextMonth.Month()
		candidate = clampDay(y, m, day)
	}
	return time.Date(y, m, candidate, 0, 0, 0, 0, lagosLoc).Format("2006-01-02")
}

func clampDay(year int, month time.Month, day int) int {
	lastDay := time.Date(year, month+1, 0, 0, 0, 0, 0, lagosLoc).Day()
	if day > lastDay {
		return lastDay
	}
	if day < 1 {
		return 1
	}
	return day
}
