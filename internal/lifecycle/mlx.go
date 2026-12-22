package lifecycle

import (
	"strconv"

	"github.com/iansmith/aatoolkit/config"
)

// MLXCommand builds the mlx-serve invocation for s, per
// design/aa-server-status.md §4:
//
//	mlx-serve serve <model> --host <host> --port <port>
//
// host/port are auto-appended; aatoolkit adds no other flags of its own.
//
// s.Args is appended last, after every built-in flag. The order is the
// contract: mlx-serve takes the last occurrence of a repeated flag, so an
// operator can override a built-in by naming it again in args. That is
// deliberate — args exists so the fleet config can reach mlx-serve knobs this
// package does not model (--prefix-cache-mem, --prefix-cache-disk,
// --kv-quant), and a precedence that let the built-ins win would make it
// unable to correct them.
//
// The one hazard that buys: --host/--port are derived from s.Host/s.Port and
// feed the supervisor's own port observation, so an args entry contradicting
// them would break port observation rather than merely being ignored. Nothing
// rejects that today; see AATK-91.
func MLXCommand(s config.Server) (command string, args []string) {
	args = []string{
		"serve",
		s.Model,
		"--host", s.Host,
		"--port", strconv.Itoa(s.Port),
	}
	args = append(args, s.Args...)
	return "mlx-serve", args
}

// LaunchMLX launches s (an mlx-type server) under logDir using the common
// launch core.
func LaunchMLX(logDir string, s config.Server) (*Process, error) {
	command, args := MLXCommand(s)
	return launchWithCommand(logDir, s, command, args)
}
