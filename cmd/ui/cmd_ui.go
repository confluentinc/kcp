package ui

import (
	"fmt"

	"github.com/confluentinc/kcp/cmd/ui/api"
	"github.com/confluentinc/kcp/internal/services/hcl"
	"github.com/confluentinc/kcp/internal/services/report"
	"github.com/confluentinc/kcp/internal/utils"
	"github.com/spf13/cobra"
)

var (
	host      string
	port      string
	stateFile string
)

func NewUICmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Start the UI",
		Long: `Starts the kcp UI — a local web app for visualising and analysing kcp-state.json (clusters, costs, metrics, TCO) and for generating migration assets via a guided wizard.

Runs entirely locally on ` + "`http://localhost:<port>`" + ` (default ` + "`5556`" + `); no data leaves your machine.

By default the server binds to localhost and is reachable only from this machine. Inside a container, bind all interfaces with ` + "`--host 0.0.0.0`" + ` so the published port reaches the server, and publish the port on loopback only: ` + "`docker run -p 127.0.0.1:5556:5556 ... kcp ui --host 0.0.0.0`" + `. The UI has no authentication. Any other ` + "`--host`" + ` value is rejected at startup, and using the UI from another machine isn't supported.

The UI answers only requests addressed to localhost or a loopback IP address such as 127.0.0.1 or ::1, so open it as ` + "`http://localhost:<port>`" + `. This blocks DNS rebinding, where a web page in your browser points its own domain at 127.0.0.1 to read the UI's responses. Publishing the port on loopback does not prevent that. The check does not stop a web page from sending requests it cannot read the response to.`,
		Example: `  # Default port (5556), localhost only
  kcp ui

  # Custom port
  kcp ui --port 8080

  # Inside a container: bind all interfaces and publish the port on loopback only
  # (Docker: -p 127.0.0.1:5556:5556). The UI has no authentication.
  kcp ui --host 0.0.0.0

  # Pre-load a state file on launch
  kcp ui --state-file kcp-state.json`,
		SilenceErrors: true,
		PreRunE:       preRunUI,
		RunE:          runStartUI,
	}

	cmd.Flags().StringVar(&host, "host", "localhost", "Host/interface to bind the UI server to: localhost, a loopback IP address, or a wildcard (0.0.0.0, ::). Other values are rejected. Use 0.0.0.0 inside a container so the published port reaches the server; the UI has no authentication, so publish the port on loopback only (for example Docker: -p 127.0.0.1:<port>:<port>)")
	cmd.Flags().StringVar(&port, "port", "5556", "Port to run the UI server on")
	cmd.Flags().StringVar(&stateFile, "state-file", "", "Path to a KCP state file to pre-load")

	return cmd
}

func preRunUI(cmd *cobra.Command, args []string) error {
	if err := utils.BindEnvToFlags(cmd); err != nil {
		return err
	}

	return nil
}

func runStartUI(cmd *cobra.Command, args []string) error {
	opts, err := parseUICmdOpts()
	if err != nil {
		return fmt.Errorf("failed to parse UI cmd opts: %v", err)
	}

	reportService := report.NewReportService()
	targetInfraHCLService := hcl.NewTargetInfraHCLService()
	migrationInfraHCLService := hcl.NewMigrationInfraHCLService()
	migrationScriptsHCLService := hcl.NewMigrationScriptsHCLService()

	ui, err := api.NewUI(reportService, targetInfraHCLService, migrationInfraHCLService, migrationScriptsHCLService, *opts)
	if err != nil {
		return err
	}
	if err := ui.Run(); err != nil {
		return fmt.Errorf("failed to start the UI: %v", err)
	}

	return nil
}

func parseUICmdOpts() (*api.UICmdOpts, error) {
	opts := api.UICmdOpts{
		Host:      host,
		Port:      port,
		StateFile: stateFile,
	}

	return &opts, nil
}
