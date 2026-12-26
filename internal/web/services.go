package web

// schedAPI decouples internal/web core and sub-panel handlers from
// nano/internal/sched so panel_media and panel_tools binaries do not link the
// scheduler, cron, or subscription engine.
type schedAPI interface {
	ReloadSchedule()
	Trigger(idOrName, reason string) (string, error)
	StopRun(runID string) error
	TriggerSubscriptionSync(subID string) (string, error)
	TriggerDownloadNow(rawURL, optID string) (string, error)
	RunTerminalCommand(cmd, cwd string, timeoutSec int) (string, error)
	ActiveHandlesCount() int
	QueueLen() int
}

// SetSched attaches a scheduler implementation (typically *sched.Service).
func (s *Server) SetSched(sc any) { s.sched = sc }

// SetDL attaches a media downloader implementation (typically *dl.Service).
func (s *Server) SetDL(dls any) { s.dl = dls }

func (s *Server) scheduler() schedAPI {
	sc, _ := s.sched.(schedAPI)
	return sc
}
