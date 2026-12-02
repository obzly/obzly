package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"obzly/internal/features/audit_logs"
	users_repositories "obzly/internal/features/users/repositories"
)

// rotateMasterSecretOptions are `obzly rotate-master-secret`'s flags
// (docs/runbooks/master-key-rotation.md).
type rotateMasterSecretOptions struct {
	Status bool
	Retire bool
	Force  bool
	Settle time.Duration
}

// runRotateMasterSecret is `obzly rotate-master-secret`, run next to a live
// server once it has migrated: rotate (or finish an interrupted rotation),
// --status, or --retire. Exit code 2 when values were left behind.
func runRotateMasterSecret(args []string) int {
	options, err := parseRotateMasterSecret(args, os.Stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "rotate-master-secret:", err)
		}
		return 1
	}
	audit := audit_logs.GetAuditLogService()

	switch {
	case options.Status:
		status, err := users_repositories.MasterKeyStatusNow()
		if err != nil {
			fmt.Fprintln(os.Stderr, "rotate-master-secret:", err)
			return 1
		}
		printMasterKeyStatus(os.Stdout, status)
		return 0

	case options.Retire:
		retired, err := users_repositories.RetireMasterKeys(options.Force)
		if err != nil {
			fmt.Fprintln(os.Stderr, "rotate-master-secret:", err)
			if errors.Is(err, users_repositories.ErrRetireTooSoon) {
				fmt.Fprintln(os.Stderr, "Add --force to retire now and sign out everyone whose session they signed.")
			}
			return 1
		}
		if len(retired) == 0 {
			fmt.Println("No key to retire: the database holds only the active key.")
		} else {
			audit.WriteAuditLog("Master keys retired: "+strings.Join(retired, ", "), nil, nil)
			fmt.Printf("Retired %s.\n", strings.Join(retired, ", "))
		}
		fmt.Printf("Keys still set in %s or %s other than the active one can be removed there now.\n",
			users_repositories.MasterKeyEnv, users_repositories.MasterKeyFileEnv)
		return 0
	}

	report, err := users_repositories.RotateMasterKey(options.Settle, os.Stdout)
	if report != nil && report.ActiveKeyID != "" {
		verb := "Rotated the master key to"
		if report.Resumed {
			verb = "Finished the rotation to"
		}
		audit.WriteAuditLog(fmt.Sprintf("%s %s (%d values re-encrypted)", verb, report.ActiveKeyID,
			report.Reencrypted), nil, nil)
		fmt.Printf("%s %s: %d values re-encrypted, %d could not be decrypted, %d not on the new key.\n",
			verb, report.ActiveKeyID, report.Reencrypted, report.Failed, report.Remaining)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rotate-master-secret:", err)
		return 1
	}
	if report.Remaining > 0 {
		fmt.Println("Run it again to retry; --status shows which keys they use.")
		return 2
	}
	fmt.Printf("Older keys still verify sessions and decrypt; retire them with --retire after %s.\n",
		time.Now().UTC().Add(users_repositories.MasterKeySessionLifetime).Format("2006-01-02"))
	return 0
}

func parseRotateMasterSecret(args []string, output io.Writer) (rotateMasterSecretOptions, error) {
	var options rotateMasterSecretOptions
	flags := flag.NewFlagSet("rotate-master-secret", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.BoolVar(&options.Status, "status", false,
		"show the master keys and how many stored secrets use each; change nothing")
	flags.BoolVar(&options.Retire, "retire", false,
		"delete the keys no stored secret uses any more; sessions they signed end")
	flags.BoolVar(&options.Force, "force", false,
		"with --retire: don't wait for the sessions the older keys signed to expire")
	flags.DurationVar(&options.Settle, "settle", users_repositories.MasterKeySettleTime,
		"wait this long after activating the new key before re-encrypting, so every replica uses it")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	switch {
	case flags.NArg() > 0:
		return options, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	case options.Status && options.Retire:
		return options, errors.New("--status and --retire don't go together")
	case options.Force && !options.Retire:
		return options, errors.New("--force only goes with --retire")
	case options.Settle < 0:
		return options, errors.New("--settle can't be negative")
	}
	return options, nil
}

func printMasterKeyStatus(output io.Writer, status *users_repositories.MasterKeyStatus) {
	writer := tabwriter.NewWriter(output, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(writer, "KEY\tSTATE\tSOURCE\tAVAILABLE\tSTORED VALUES\tACTIVATED")
	for _, key := range status.Keys {
		state := "decrypt and verify only"
		if key.Active {
			state = "active"
		}
		if key.Legacy {
			state += " (original)"
		}
		activated := "-"
		if key.ActivatedAt != nil {
			activated = key.ActivatedAt.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%t\t%d\t%s\n",
			key.ID, state, key.Source, key.Available, key.StoredValues, activated)
	}
	_ = writer.Flush()
	if status.PendingValues > 0 {
		_, _ = fmt.Fprintf(output, "\n%d stored values are not on the active key yet: run rotate-master-secret.\n",
			status.PendingValues)
	}
	if status.UnknownValues > 0 {
		_, _ = fmt.Fprintf(output, "%d stored values use a key this server doesn't have and can't be read.\n",
			status.UnknownValues)
	}
	if status.UnimportedSecrets > 0 {
		_, _ = fmt.Fprintln(output, "secret_keys holds a key the ring doesn't: see docs/runbooks/backup-restore.md.")
	}
}

// logMasterKeys stops a replica that can't use the active master key (it
// could neither read stored secrets nor verify sessions) and says where the
// key lives.
func logMasterKeys(log *slog.Logger) {
	status, err := users_repositories.MasterKeyStatusNow()
	if err != nil {
		log.Error("Failed to load the master keys", "error", err)
		os.Exit(1)
	}
	for _, key := range status.Keys {
		switch {
		case key.Active && !key.Available:
			log.Error("The active master key is supplied through the environment but this replica doesn't have it",
				"key", key.ID, "env", users_repositories.MasterKeyEnv)
			os.Exit(1)
		case key.Active && key.Source == "database":
			log.Info("The master key is stored in the database; set " + users_repositories.MasterKeyEnv +
				" to keep it outside (docs/runbooks/master-key-rotation.md)")
		case key.Active:
			log.Info("Master key loaded", "key", key.ID, "source", key.Source)
		case key.Source == "environment" && key.CreatedAt == nil:
			log.Warn("A key in "+users_repositories.MasterKeyEnv+" is not in use yet: run `obzly rotate-master-secret`",
				"key", key.ID)
		}
	}
	if status.PendingValues > status.UnknownValues {
		log.Warn("Stored secrets still use an older master key: run `obzly rotate-master-secret` to finish",
			"values", status.PendingValues-status.UnknownValues)
	}
	if status.UnknownValues > 0 {
		log.Error("Stored secrets use a master key this server doesn't have and can't be read",
			"values", status.UnknownValues)
	}
	if status.UnimportedSecrets > 0 {
		log.Error("secret_keys holds a key the master key ring doesn't (a data-only restore over a started " +
			"install?): see docs/runbooks/backup-restore.md")
	}
}
