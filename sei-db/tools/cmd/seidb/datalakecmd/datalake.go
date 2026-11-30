// Package datalakecmd is the seidb datalake command: tools for inspecting, moving and pruning the data a node keeps in
// a data lake.
package datalakecmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// parallelismFlag names the flag setting how many requests a command keeps in flight to the bucket.
const parallelismFlag = "parallelism"

// defaultLiveWriterCheckInterval is how long the live-writer check waits between its two reads of each store.
const defaultLiveWriterCheckInterval = 3 * time.Second

// progressInterval is the least time between two progress lines.
const progressInterval = 5 * time.Second

// bucketArgUsage describes the bucket argument in help text.
const bucketArgUsage = "<bucket> is a Go CDK URL: s3://bucket uses the AWS default credential chain, " +
	"r2://bucket?account_id=<id> uses R2_ACCESS_KEY_ID and R2_SECRET_ACCESS_KEY, and file:///path is a local " +
	"directory."

// environment is what the commands take from the process they run in.
type environment struct {
	// Asks the user to approve what a writing command is about to do.
	confirmation confirmation

	// How long the live-writer check waits between its two reads of each store.
	liveWriterCheckInterval time.Duration
}

// DataLakeCmd returns the seidb datalake command.
func DataLakeCmd() *cobra.Command {
	return newDataLakeCmd(environment{
		confirmation:            terminalConfirmation{},
		liveWriterCheckInterval: defaultLiveWriterCheckInterval,
	})
}

// newDataLakeCmd returns the seidb datalake command, running in env.
func newDataLakeCmd(env environment) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "datalake",
		Short: "Inspect, move and prune the data a node keeps in a data lake",
		Long: "Commands act on every data type a node uploads, keyed by block number. A command ending in " +
			"-raw acts on one store named by the caller, keyed by its raw key.\n\n" + bucketArgUsage,
	}
	cmd.PersistentFlags().Int(parallelismFlag, 16, "Number of requests kept in flight to the bucket")
	cmd.AddCommand(
		newShowRangeCmd(),
		newShowRangeRawCmd(),
		newLsStoresCmd(),
		newLsKeysRawCmd(),
		newFindGapsCmd(),
		newFindGapsRawCmd(),
		newObjectNameToKeyCmd(),
		newKeyToObjectNameCmd(),
		newDownloadObjectsCmd(),
		newDownloadObjectsRawCmd(),
		newUploadObjectsCmd(env),
		newUploadObjectsRawCmd(env),
		newPruneBelowCmd(env),
		newPruneBelowRawCmd(env),
		newRollbackCmd(env),
		newRollbackRawCmd(env),
		newBootstrapLocalStorageCmd(),
		newUploadFromLocalStorageCmd(env),
	)
	for _, subcommand := range cmd.Commands() {
		subcommand.SilenceUsage = true
		// seidb's main prints the returned error.
		subcommand.SilenceErrors = true
	}
	return cmd
}

// confirmWrite checks that nothing is writing the stores named storeNames, then asks the user to approve the plan the
// command has printed. It returns false if the user declined.
func (env environment) confirmWrite(
	cmd *cobra.Command,
	config cdkdatalake.DataLakeConfig,
	storeNames []string,
) (bool, error) {
	err := lakeops.CheckNoLiveWriter(cmd.Context(), config, storeNames, env.liveWriterCheckInterval)
	if err != nil {
		return false, err
	}

	approved, err := env.confirmation.Confirm(cmd)
	if err != nil {
		return false, fmt.Errorf("confirm: %w", err)
	}
	if !approved {
		printf(cmd.OutOrStdout(), "Cancelled; nothing was changed.\n")
	}
	return approved, nil
}

// confirmation asks the user to approve what a writing command is about to do.
type confirmation interface {
	// Confirm reports whether the user approved the plan the command has printed.
	Confirm(cmd *cobra.Command) (bool, error)
}

var _ confirmation = terminalConfirmation{}

// terminalConfirmation asks the user on the terminal. It refuses when standard input is not a terminal.
type terminalConfirmation struct{}

// Confirm reports whether the user approved the plan the command has printed.
func (terminalConfirmation) Confirm(cmd *cobra.Command) (bool, error) {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false, fmt.Errorf("inspect standard input: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return false, errors.New("this command changes the data lake, and must be confirmed on a terminal")
	}
	printf(cmd.OutOrStdout(), "\nStop any node writing to this bucket before continuing.\nProceed? [y/N] ")
	answer, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read the answer: %w", err)
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes", nil
}

// bucketConfig returns the configuration the command opens the bucket named by bucketURL with.
func bucketConfig(cmd *cobra.Command, bucketURL string) (cdkdatalake.DataLakeConfig, error) {
	parallelism, err := cmd.Flags().GetInt(parallelismFlag)
	if err != nil {
		return cdkdatalake.DataLakeConfig{}, fmt.Errorf("read --%s: %w", parallelismFlag, err)
	}
	if parallelism < 1 {
		return cdkdatalake.DataLakeConfig{}, fmt.Errorf(
			"--%s must be at least 1, got %d", parallelismFlag, parallelism)
	}
	config := cdkdatalake.DefaultDataLakeConfig()
	config.BucketURL = bucketURL
	config.ReaderCount = parallelism
	config.WriterCount = parallelism
	config.PrefetchDepth = parallelism
	// Each queued write holds a whole object, so the queues are sized for memory rather than throughput.
	config.WorkBufferSize = parallelism
	config.RequestBufferSize = parallelism
	return config, nil
}

// parseKey parses arg, the argument named name, as a key.
func parseKey(arg string, name string) (uint64, error) {
	key, err := strconv.ParseUint(arg, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a key: %w", name, arg, err)
	}
	return key, nil
}

// addKeyRangeFlags adds --from and --to, which bound the keys the command acts on. unit names the keys in help text,
// such as "block" or "key".
func addKeyRangeFlags(cmd *cobra.Command, unit string) {
	cmd.Flags().Uint64("from", 0, fmt.Sprintf("Lowest %s to act on (default: the lowest)", unit))
	cmd.Flags().Uint64("to", 0, fmt.Sprintf("Highest %s to act on (default: the highest)", unit))
}

// keyRangeFromFlags returns the keys --from and --to bound, every key when neither is given.
func keyRangeFromFlags(cmd *cobra.Command) (from uint64, to uint64, err error) {
	from, err = cmd.Flags().GetUint64("from")
	if err != nil {
		return 0, 0, fmt.Errorf("read --from: %w", err)
	}
	to = math.MaxUint64
	if cmd.Flags().Changed("to") {
		to, err = cmd.Flags().GetUint64("to")
		if err != nil {
			return 0, 0, fmt.Errorf("read --to: %w", err)
		}
	}
	if from > to {
		return 0, 0, fmt.Errorf("--from %d is above --to %d", from, to)
	}
	return from, to, nil
}

// printf writes to w, ignoring a failed write: the commands write to a terminal or a pipe, where a failure cannot be
// acted on.
func printf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// plural returns count followed by noun, with an "s" unless count is 1.
func plural(count uint64, noun string) string {
	return fmt.Sprintf("%d %s", count, pluralNoun(count, noun))
}

// pluralNoun returns noun, with an "s" unless count is 1.
func pluralNoun(count uint64, noun string) string {
	if count == 1 {
		return noun
	}
	return noun + "s"
}

// keySpan describes the keys from first to last.
func keySpan(first uint64, last uint64) string {
	if first == last {
		return strconv.FormatUint(first, 10)
	}
	return fmt.Sprintf("%d..%d", first, last)
}

var _ lakeops.ProgressReporter = (*progressPrinter)(nil)

// progressPrinter prints the progress of a long-running operation, at most one line per progressInterval.
type progressPrinter struct {
	// Receives the progress lines.
	writer io.Writer

	// Names the work counted, such as "blocks: keys checked".
	activity string

	// When the operation started.
	start time.Time

	// When the last line was printed.
	last time.Time
}

// newProgressPrinter returns a progressPrinter printing the progress of activity to writer, whose first line is
// printed no sooner than progressInterval from now.
func newProgressPrinter(writer io.Writer, activity string) *progressPrinter {
	now := time.Now()
	return &progressPrinter{writer: writer, activity: activity, start: now, last: now}
}

// ReportProgress prints a progress line, unless one was printed less than progressInterval ago.
func (p *progressPrinter) ReportProgress(done uint64, total uint64) {
	if time.Since(p.last) < progressInterval {
		return
	}
	p.last = time.Now()
	printf(p.writer, "%s: %d of %d, %.0f per second\n",
		p.activity, done, total, float64(done)/time.Since(p.start).Seconds())
}
