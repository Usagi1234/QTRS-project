package schedule

import "errors"

// LoadSecret fails closed on Windows: file ownership and link count, which the
// other platforms verify, are not checked there. Only the parked AI webhook and
// the news scheduler use it.
func LoadSecret(string, ...string) ([]byte, error) {
	return nil, errors.New("scheduler secret files are not supported on Windows (fail closed)")
}
