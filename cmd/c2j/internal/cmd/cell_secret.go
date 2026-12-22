package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"unicode/utf8"

	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/cmd/c2j/internal/swfruntime"
	"github.com/colony-2/c2j/pkg/cellref"
	"github.com/colony-2/c2j/pkg/cellsecret"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

func newSecretAdminCmd(operation string) *cobra.Command {
	var uri, cellName, valueFile, revision string
	var ifAbsent bool
	command := &cobra.Command{Use: operation + " NAME", Short: operation + " a tenant secret or an explicit cell override", Args: cobra.ExactArgs(1)}
	if operation == "list" {
		command.Use, command.Short, command.Args = "list", "List tenant secret names or explicit cell override metadata", cobra.NoArgs
	}
	command.Flags().StringVar(&uri, "jobdb", "", "JobDB URI selecting the project (http(s)://host/project)")
	command.Flags().StringVar(&cellName, "cell", "", "Registered cell name or retained alias (omit for tenant scope)")
	if operation != "list" {
		command.Flags().StringVar(&revision, "if-match", "", "Require this unquoted override revision (requires --cell)")
	}
	if operation == "set" {
		command.Flags().StringVarP(&valueFile, "value-file", "f", "", "Read the value from a file, or - for redirected stdin (required)")
		_ = command.MarkFlagRequired("value-file")
		command.Flags().BoolVar(&ifAbsent, "if-absent", false, "Create only if the cell override does not exist (requires --cell)")
	}
	command.RunE = func(cmd *cobra.Command, args []string) error {
		cellScoped := cmd.Flags().Changed("cell")
		if cellScoped {
			if err := jobdb.ValidateCellName(cellName); err != nil {
				return fmt.Errorf("--cell must be a registered cell name: %w", err)
			}
		} else if cmd.Flags().Changed("if-match") || cmd.Flags().Changed("if-absent") {
			return errors.New("secret override preconditions require --cell")
		}
		if cmd.Flags().Changed("if-match") && revision == "" {
			return errors.New("--if-match requires a nonempty revision")
		}
		if ifAbsent && revision != "" {
			return errors.New("--if-absent and --if-match cannot be combined")
		}
		if operation == "set" && valueFile == "" {
			return errors.New("--value-file requires a file path or - for redirected stdin")
		}

		ctx := cmd.Context()
		target, err := defaults.ResolveJobDBTarget(ctx, "", uri)
		if err != nil {
			return err
		}
		if target.Embedded || target.TenantID == "" || target.RuntimeURL == "" {
			return errors.New("secret administration requires a remote JobDB project (http(s)://host/project)")
		}
		if !cellScoped {
			return runTenantSecretCmd(cmd, operation, args, valueFile, target.RuntimeURL, target.TenantID)
		}
		remote, err := swfruntime.OpenCellSecretRemote(target.RuntimeURL)
		if err != nil {
			return fmt.Errorf("connect to JobDB for cell secret administration: %w", err)
		}
		cell, err := cellref.ResolveTarget(ctx, cellref.Registry(remote, target.TenantID), cellName, "")
		if err != nil {
			return fmt.Errorf("resolve cell for secret administration: %w", err)
		}
		if cell.CellID == "" {
			return fmt.Errorf("registered cell %q has no ID", cellName)
		}

		client := cellsecret.New(remote)
		out := cmd.OutOrStdout()
		switch operation {
		case "list":
			items, err := client.List(ctx, target.TenantID, cell.CellID)
			if err != nil {
				return fmt.Errorf("list cell secret overrides: %w", err)
			}
			if items == nil {
				items = []jobdb.CellSecretOverride{}
			}
			return json.NewEncoder(out).Encode(items)
		case "set":
			value, err := readCellSecretValue(cmd.InOrStdin(), valueFile)
			if err != nil {
				return err
			}
			item, err := client.Set(ctx, target.TenantID, cell.CellID, args[0], value, cellsecret.SetOptions{ExpectedRevision: revision, IfAbsent: ifAbsent})
			if err != nil {
				return fmt.Errorf("set cell secret override: %w", err)
			}
			return json.NewEncoder(out).Encode(item)
		case "remove":
			if err := client.Remove(ctx, target.TenantID, cell.CellID, args[0], cellsecret.RemoveOptions{ExpectedRevision: revision}); err != nil {
				return fmt.Errorf("remove cell secret override: %w", err)
			}
			_, err := fmt.Fprintln(out, "Removed explicit cell secret override.")
			return err
		}
		return errors.New("unknown cell secret operation")
	}
	return command
}

func runTenantSecretCmd(cmd *cobra.Command, operation string, args []string, valueFile, serverURL, tenant string) error {
	admin := swfruntime.OpenTenantSecretAdmin(serverURL)
	ctx, out := cmd.Context(), cmd.OutOrStdout()
	switch operation {
	case "list":
		names, err := admin.ListDevSecretNames(ctx, tenant)
		if err != nil {
			return fmt.Errorf("list tenant secrets: %w", err)
		}
		return json.NewEncoder(out).Encode(names)
	case "set":
		value, err := readCellSecretValue(cmd.InOrStdin(), valueFile)
		if err != nil {
			return err
		}
		if err := admin.SetDevSecret(ctx, tenant, args[0], value); err != nil {
			return fmt.Errorf("set tenant secret: %w", err)
		}
		_, err = fmt.Fprintln(out, "Set tenant secret.")
		return err
	case "remove":
		if err := admin.RemoveDevSecret(ctx, tenant, args[0]); err != nil {
			return fmt.Errorf("remove tenant secret: %w", err)
		}
		_, err := fmt.Fprintln(out, "Removed tenant secret.")
		return err
	}
	return errors.New("unknown tenant secret operation")
}

func readCellSecretValue(stdin io.Reader, path string) (string, error) {
	reader := stdin
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return "", errors.New("could not open --value-file; check the path and read permissions")
		}
		defer file.Close()
		reader = file
	}
	if file, ok := reader.(*os.File); ok && (isatty.IsTerminal(file.Fd()) || isatty.IsCygwinTerminal(file.Fd())) {
		return "", errors.New("refusing to read a secret value from a terminal; use a file or redirect stdin")
	}
	limit := jobdb.SecretLimits{}.WithDefaults().MaxResponseBytes
	value, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return "", errors.New("could not read the secret value from --value-file or stdin")
	}
	if int64(len(value)) > limit {
		return "", jobdb.ErrSecretRequestTooLarge
	}
	if !utf8.Valid(value) {
		return "", fmt.Errorf("secret value must be UTF-8: %w", jobdb.ErrInvalidSecretRequest)
	}
	return string(value), nil
}
