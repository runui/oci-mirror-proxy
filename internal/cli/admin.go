package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/runui/oci-mirror-proxy/internal/admin"
	"github.com/runui/oci-mirror-proxy/internal/config"
	"github.com/runui/oci-mirror-proxy/internal/ociapi"
	"github.com/spf13/cobra"
)

// newStatusCommand constructs a command that prints the health of every upstream of a running proxy.
func newStatusCommand(stdout, stderr io.Writer) *cobra.Command {
	cmd := leafCommand("status", "Show upstream health")
	fs := cmd.Flags()
	verbose := fs.Bool("verbose", false, "show transfer rates, probes and switches")
	asJSON := fs.Bool("json", false, "print machine-readable upstream statistics")
	configPath := fs.String("config", "", "deprecated compatibility flag; ignored")
	socketFlag := fs.String("admin-socket", "", "admin socket path (default: configuration or per-user location)")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		socket, err := resolveAdminSocket(*socketFlag, *configPath)
		if err != nil {
			return err
		}
		st, err := admin.NewClient(socket).Status()
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(st)
		}
		fmt.Fprintf(stdout, "listen: %s\n\n", st.Listen)
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprint(tw, "REGISTRY\tUPSTREAM\tSTATE\tBREAKER\tREQUESTS\tFAILURES\tLAST LATENCY")
		if *verbose {
			fmt.Fprint(tw, "\tSPEED\tEWMA\tACTIVE\tPROBES OK/TOTAL\tIN/OUT\tBAD RANGE")
		}
		fmt.Fprintln(tw)
		for _, reg := range st.Registries {
			for _, up := range reg.Upstreams {
				state := "enabled"
				if up.Disabled {
					state = "disabled"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%s",
					reg.Alias, up.URL, state, up.Breaker, up.Requests, up.Failures, up.LastLatency)
				if *verbose {
					last, avg := "-", "-"
					if !up.LastSampleAt.IsZero() {
						last, avg = transferRate(up.LastDownloadBPS), transferRate(up.EWMADownloadBPS)
					}
					fmt.Fprintf(tw, "\t%s\t%s\t%d\t%d/%d\t%d/%d\t%d", last, avg, up.ActiveDownloads, up.ProbeSuccesses, up.ProbeAttempts, up.SwitchesIn, up.SwitchesOut, up.RangeRejections)
				}
				fmt.Fprintln(tw)
			}
		}
		return tw.Flush()
	}
	return cmd
}

func transferRate(rate int64) string {
	if rate >= 1<<20 {
		return fmt.Sprintf("%.1f MiB/s", float64(rate)/(1<<20))
	}
	if rate >= 1024 {
		return fmt.Sprintf("%.1f KiB/s", float64(rate)/1024)
	}
	return fmt.Sprintf("%d B/s", rate)
}

func newDownloadsCommand(stdout io.Writer) *cobra.Command {
	cmd := leafCommand("downloads", "Show active blob downloads")
	socket := cmd.Flags().String("admin-socket", "", "admin socket path")
	asJSON := cmd.Flags().Bool("json", false, "print machine-readable download progress")
	cmd.RunE = func(_ *cobra.Command, _ []string) error {
		c, err := adminClient(*socket, "")
		if err != nil {
			return err
		}
		active, err := c.Downloads()
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(active)
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tREPOSITORY\tLAYER\tPROGRESS\tSPEED\tSTATE\tPROBES\tSWITCHES\tUPSTREAM")
		for _, d := range active.Downloads {
			progress := "-"
			if d.Total > 0 {
				progress = fmt.Sprintf("%.1f%%", 100*float64(d.Transferred)/float64(d.Total))
			}
			fmt.Fprintf(tw, "%d\t%s/%s\t%.12s\t%s\t%s\t%s\t%d\t%d\t%s\n", d.ID, d.Registry, d.Repository, strings.TrimPrefix(d.Digest, "sha256:"), progress, transferRate(d.Rate), d.State, d.Attempts, d.Switches, d.Upstream)
		}
		return tw.Flush()
	}
	return cmd
}

// newReloadCommand constructs a command that asks a running proxy to re-read its configuration file.
func newReloadCommand(stdout, stderr io.Writer) *cobra.Command {
	cmd := leafCommand("reload", "Reload the running proxy configuration")
	fs := cmd.Flags()
	configPath := fs.String("config", "", "deprecated compatibility flag; ignored")
	socketFlag := fs.String("admin-socket", "", "admin socket path (default: configuration or per-user location)")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		socket, err := resolveAdminSocket(*socketFlag, *configPath)
		if err != nil {
			return err
		}
		return admin.NewClient(socket).Reload()
	}
	return cmd
}

// newUpstreamAction constructs an operation that manages the upstreams of a registry in a running proxy.
func newUpstreamAction(action string) *cobra.Command {
	cmd := leafCommand(action, upstreamDescriptions[action])
	fs := cmd.Flags()
	configPath := fs.String("config", "", "deprecated compatibility flag; ignored")
	socketFlag := fs.String("admin-socket", "", "admin socket path (default: configuration or per-user location)")
	registry := fs.String("registry", ociapi.DefaultAlias, "registry alias")

	switch action {
	case "list":
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			client, err := adminClient(*socketFlag, *configPath)
			if err != nil {
				return err
			}
			ups, err := client.ListUpstreams(*registry)
			if err != nil {
				return err
			}
			return printUpstreams(cmd.OutOrStdout(), ups)

		}
	case "add":
		id := fs.String("id", "", "optional legacy upstream label")
		url := fs.String("url", "", "base URL of the Registry v2 endpoint")
		authType := fs.String("auth", config.AuthNone, "none, basic or token")
		username := fs.String("username", "", "username for basic or token auth")
		passwordRef := fs.String("password-ref", "", "secret reference, e.g. env:MIRROR_PASSWORD or file:/run/secrets/pw")
		connect := fs.String("connect", "", "TCP + TLS connection timeout, e.g. 10s (default 10s)")
		firstByte := fs.String("first-byte", "", "response header timeout, e.g. 5s (default 5s)")
		overall := fs.String("overall", "", "timeout for metadata requests, e.g. 60s (default 60s)")
		caFile := fs.String("ca-file", "", "extra CA certificate file for this upstream")
		insecure := fs.Bool("insecure-skip-verify", false, "disable TLS verification for this upstream (not recommended)")
		disabled := fs.Bool("disabled", false, "add the upstream but keep it out of rotation")
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			if *url == "" {
				return fmt.Errorf("%w: --url is required", errUsage)
			}
			client, err := adminClient(*socketFlag, *configPath)
			if err != nil {
				return err
			}
			spec := admin.UpstreamSpec{
				ID:        *id,
				URL:       *url,
				Disabled:  *disabled,
				Connect:   *connect,
				FirstByte: *firstByte,
				Overall:   *overall,
				Auth: admin.AuthSpec{
					Type:     *authType,
					Username: *username,
					Password: *passwordRef,
				},
				TLS: admin.TLSSpec{CAFile: *caFile, InsecureSkipVerify: *insecure},
			}
			if err := client.AddUpstream(*registry, spec); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "added upstream %s to %s\n", *url, *registry)
			return nil

		}
	case "enable", "disable", "remove":
		id := fs.String("id", "", "upstream identifier")
		url := fs.String("url", "", "upstream URL (preferred over legacy --id)")
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			if *url != "" {
				if *id != "" {
					return fmt.Errorf("%w: --url and --id are mutually exclusive", errUsage)
				}
				*id = *url
			}
			if *id == "" {
				return fmt.Errorf("%w: --url or legacy --id is required", errUsage)
			}
			client, err := adminClient(*socketFlag, *configPath)
			if err != nil {
				return err
			}
			switch action {
			case "remove":
				err = client.RemoveUpstream(*registry, *id)
			default:
				err = client.SetUpstreamDisabled(*registry, *id, action == "disable")
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s upstream %s in %s\n", pastTense(action), *id, *registry)
			return nil

		}
	}
	return cmd
}

func adminClient(socketFlag, configPath string) (*admin.Client, error) {
	socket, err := resolveAdminSocket(socketFlag, configPath)
	if err != nil {
		return nil, err
	}
	return admin.NewClient(socket), nil
}

func pastTense(action string) string {
	switch action {
	case "enable":
		return "enabled"
	case "disable":
		return "disabled"
	default:
		return "removed"
	}
}

func printUpstreams(w io.Writer, ups []admin.UpstreamSpec) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tURL\tAUTH\tSTATE\tFIRST BYTE\tOVERALL")
	for _, u := range ups {
		state := "enabled"
		if u.Disabled {
			state = "disabled"
		}
		auth := u.Auth.Type
		if auth == "" {
			auth = config.AuthNone
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", u.ID, u.URL, auth, state, orDefault(u.FirstByte, "5s"), orDefault(u.Overall, "60s"))
	}
	return tw.Flush()
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
