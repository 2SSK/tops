package cli

import (
	"io"
	"time"

	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
)

// openRunLog starts the log of req, a run of command on env (TRD "Run log"), with who
// started it; from then on an error names the log. --debug copies each record to stderr.
func openRunLog(cmd *cobra.Command, opts *Options, env *fleet.Env, req wire.Request, command string) (*runlog.Run, error) {
	var debug io.Writer
	if opts.Debug {
		debug = cmd.ErrOrStderr()
	}
	log, err := runlog.Open(runlog.Dir(opts.Getenv), req.RunID, env.Name, env.Cluster.Cluster, command, debug)
	if err != nil {
		return nil, err
	}
	opts.RunLog = log.Path()
	log.Info("start", "by", req.By, "apply_id", req.ApplyID, "tops_version", Version)
	return log, nil
}

// logStep logs one step of a rollout as it ended.
func logStep(log *runlog.Run, s rollout.Step) {
	log.Step(s.Node, s.Role, s.Action, s.Result, s.Error, time.Duration(s.DurationMs)*time.Millisecond)
}

// logEnd logs how the run ended: its result as the Rollout has it and, when it did not go
// well, the error's code and message.
func logEnd(log *runlog.Run, result string, err error) {
	if err == nil {
		log.Info("end", "result", "ok")
		return
	}
	log.Error("end", "result", result, "error_code", toRefusal(err).Code, "error", err.Error())
}
