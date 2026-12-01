package daemon

import (
	"github.com/rian/antitimely/internal/rpcapi"
	"github.com/rian/antitimely/internal/store"
)

// TranscriptImport replays historical Claude Code transcripts into ticks for
// the given time range. Existing (ts, project_id) pairs are skipped so the
// call is safe to re-run.
func (s *AntitimelyService) TranscriptImport(args rpcapi.TranscriptImportArgs, reply *rpcapi.TranscriptImportReply) error {
	n, err := importTranscripts(s.DB, store.New(s.DB), s.Cache.Snapshot(), s.TranscriptRoots, args.FromUnix, args.ToUnix, s.TranscriptGraceSec, s.TickIntervalSeconds)
	if err != nil {
		return err
	}
	reply.Inserted = n
	return nil
}

// HumanInputImport backfills human inputs (never ticks) so the overnight
// discount can find each night's last one after the daemon was down.
func (s *AntitimelyService) HumanInputImport(args rpcapi.HumanInputImportArgs, reply *rpcapi.HumanInputImportReply) error {
	n, err := importHumanInputs(store.New(s.DB), s.TranscriptRoots, s.CodexRoot, args.FromUnix, args.ToUnix)
	reply.Found = n
	return err
}
