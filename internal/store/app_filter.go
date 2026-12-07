package store

import "strings"

// appIDFilter returns the SQL fragment " AND <column> IN (?, …)" and its arguments that
// restrict a query to appIDs (003 FR-004: the lists of a scoped token). nil means
// "every app" (no fragment); an empty, non-nil list matches nothing.
func appIDFilter(column string, appIDs []string) (string, []any) {
	if appIDs == nil {
		return "", nil
	}
	if len(appIDs) == 0 {
		return " AND 1 = 0", nil
	}
	args := make([]any, len(appIDs))
	for i, id := range appIDs {
		args[i] = id
	}
	return " AND " + column + " IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(appIDs)), ", ") + ")", args
}
