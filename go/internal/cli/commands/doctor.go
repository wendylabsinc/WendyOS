package commands

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/hostdiag"
	wendymcp "github.com/wendylabsinc/wendy/go/internal/shared/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

const doctorProbeTimeout = hostdiag.ProbeTimeout

type doctorCheck = hostdiag.Check
type doctorReport = hostdiag.Report
type doctorTargetEvidence = hostdiag.TargetEvidence

var errDoctorChecksFailed = errors.New("required diagnostic checks failed; follow the report's remediation")

type doctorDeps struct {
	homeDir  func() (string, error)
	getwd    func() (string, error)
	getenv   func(string) string
	readJSON func(string, any) error
	lookPath func(string) (string, error)
	run      func(context.Context, string, ...string) error
	firmware func(vm.Arch, string, string) error
	validate func(context.Context, wendymcp.ProjectValidationOptions) (*wendymcp.ProjectValidation, error)
	probe    func(context.Context, string) doctorTargetEvidence
}

func defaultDoctorDeps() doctorDeps {
	d := hostdiag.DefaultProbes(nil)
	return doctorDeps{homeDir: d.HomeDir, getwd: d.Getwd, getenv: d.Getenv, readJSON: d.ReadJSON, lookPath: d.LookPath, run: d.Run, firmware: d.Firmware, validate: validateMCPProject, probe: d.Probe}
}

func collectDoctorReport(ctx context.Context, d doctorDeps, project, selected string) doctorReport {
	return hostdiag.Collect(ctx, hostdiag.Probes{
		HomeDir: d.homeDir, Getwd: d.getwd, Getenv: d.getenv, ReadJSON: d.readJSON, LookPath: d.lookPath, Run: d.run, Firmware: d.firmware, Probe: d.probe,
		Validate: func(ctx context.Context, path string) (*hostdiag.Project, error) {
			v, err := d.validate(ctx, wendymcp.ProjectValidationOptions{ProjectPath: path})
			if err != nil || v == nil {
				return nil, err
			}
			return &hostdiag.Project{BuildType: v.BuildType, Valid: v.Valid}, nil
		},
	}, project, selected)
}

func newDoctorCmd() *cobra.Command { return newDoctorCmdWithDeps(defaultDoctorDeps()) }
func newDoctorCmdWithDeps(deps doctorDeps) *cobra.Command {
	var reportJSON bool
	var project string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use: "doctor", Short: "Check setup and print a sanitized local diagnostic report",
		Long: "Read-only checks for a project, Docker, QEMU, and the selected target. Does not install tools, start a VM, deploy an app, refresh credentials, or upload the report. Missing optional context is reported as unknown.",
		Args: cobra.NoArgs,
		// These override the root's config migration, telemetry notice, update,
		// skills and completion housekeeping. Doctor must not repair state implicitly.
		PersistentPreRunE:  func(*cobra.Command, []string) error { return nil },
		PersistentPostRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			if timeout <= 0 || timeout > time.Minute {
				return errors.New("diagnostic timeout must be greater than zero and at most one minute")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			selected, _ := cmd.Flags().GetString("device")
			out := collectDoctorReport(ctx, deps, project, selected)
			globalJSON, _ := cmd.Flags().GetBool("json")
			if reportJSON || globalJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				if err := enc.Encode(out); err != nil {
					return errors.New("could not write diagnostic report")
				}
			} else {
				renderDoctorReport(cmd.OutOrStdout(), out)
			}
			if !out.OK {
				return errDoctorChecksFailed
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&reportJSON, "report", false, "Print sanitized JSON to stdout; no upload or report file is created")
	cmd.Flags().StringVar(&project, "project", "", "Project directory to check (default: current directory, when recognized)")
	cmd.Flags().DurationVar(&timeout, "timeout", 20*time.Second, "Maximum duration of all checks, up to one minute")
	return cmd
}
