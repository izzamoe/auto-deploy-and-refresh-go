package deploy

import (
	"fmt"
	"strings"
	"time"
)

// rollbackWatchMaxWait is the longest the restored binary is watched (003 FR-046). A deploy that
// fails its health check and rolls back sleeps at most healthMaxWait for the NEW binary (that
// 30 s bound is unchanged) plus rollbackWatchMaxWait for the restored one.
const rollbackWatchMaxWait = healthMaxWait

// rollbackBinaryDead watches the service for the length of a normal health check after the
// previous binary was put back (003 H, FR-046). It returns the evidence when the restored binary
// is dead: the unit is failed or inactive at a sample, or its restart counter rises (a restart
// loop). Three consecutive "active" samples end the watch healthy. A unit that is still
// "activating" when the watch ends is not evidence of a dead binary (it is one that ran before and
// may start slowly), so the rollback stays a rollback.
func rollbackBinaryDead(serviceName string) error {
	baseline, haveBaseline := readNRestarts(serviceName)
	var elapsed time.Duration
	consecutive := 0
	for consecutive < healthRequiredActive && elapsed < rollbackWatchMaxWait {
		deployHealthCheckSleep(healthInterval)
		elapsed += healthInterval
		out, err := systemctlUnit("is-active", serviceName)
		state := strings.TrimSpace(string(out))
		switch {
		case err == nil && state == "active":
			consecutive++
		case state == "failed" || state == "inactive":
			return fmt.Errorf("the service is %s after the restart", state)
		default:
			consecutive = 0
		}
		if haveBaseline {
			if n, ok := readNRestarts(serviceName); ok && n > baseline {
				return fmt.Errorf("the service restarted itself %d time(s) after the restart (restart loop)", n-baseline)
			}
		}
	}
	return nil
}
