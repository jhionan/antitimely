package cli

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/rian/antitimely/internal/rpcapi"
)

func importTranscriptsCmd(args []string) int {
	fs := flag.NewFlagSet("import-transcripts", flag.ExitOnError)
	from := fs.String("from", "", "Start date: YYYY-MM-DD (default: beginning of time)")
	to := fs.String("to", "", "End date: YYYY-MM-DD (default: now)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 64
	}
	fromUnix, err := parseOptionalDate(*from, billingLocation())
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --from:", err)
		return 64
	}
	toUnix, err := parseOptionalDate(*to, billingLocation())
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --to:", err)
		return 64
	}
	if toUnix == 0 {
		toUnix = time.Now().Unix()
	}

	client, code := dialOrExit()
	if client == nil {
		return code
	}
	defer client.Close()

	var reply rpcapi.TranscriptImportReply
	if err := client.Call(rpcapi.ServiceName+".TranscriptImport",
		rpcapi.TranscriptImportArgs{FromUnix: fromUnix, ToUnix: toUnix}, &reply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("Imported %d ticks\n", reply.Inserted)
	return 0
}

func importInputsCmd(args []string) int {
	fs := flag.NewFlagSet("import-inputs", flag.ExitOnError)
	from := fs.String("from", "", "Start: YYYY-MM-DD or local YYYY-MM-DDTHH:MM:SS (required)")
	to := fs.String("to", "", "End (exclusive), same formats (default: now)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 64
	}
	fromUnix, err := parseOptionalDate(*from, billingLocation())
	if err != nil || fromUnix == 0 {
		fmt.Fprintln(os.Stderr, "usage: antitimely import-inputs --from=DATE[THH:MM:SS] [--to=DATE[THH:MM:SS]]")
		return 64
	}
	toUnix, err := parseOptionalDate(*to, billingLocation())
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --to:", err)
		return 64
	}
	if toUnix == 0 {
		toUnix = time.Now().Unix()
	}
	client, code := dialOrExit()
	if client == nil {
		return code
	}
	defer client.Close()
	var reply rpcapi.HumanInputImportReply
	if err := client.Call(rpcapi.ServiceName+".HumanInputImport",
		rpcapi.HumanInputImportArgs{FromUnix: fromUnix, ToUnix: toUnix}, &reply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("Found %d human inputs (already-recorded ones are kept once)\n", reply.Found)
	return 0
}
