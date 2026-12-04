package bootstrap

import (
	"maglane/internal/config"
	"maglane/internal/domain"
	"maglane/internal/jobs/checker/judges"
	"maglane/internal/judgestore"
	"maglane/internal/support"
	"sync"

	"github.com/charmbracelet/log"
)

var addDefaultJudgeMutex sync.Mutex

// AddDefaultJudgesToWorkspaces assigns default judges to workspaces that have none.
func AddDefaultJudgesToWorkspaces() {
	addDefaultJudgeMutex.Lock()
	defer addDefaultJudgeMutex.Unlock()

	cfg := config.GetConfig()
	workspaces := judgestore.GetWorkspacesThatDontHaveJudges()

	judgesWithRegex := make([]*domain.JudgeWithRegex, 0, len(cfg.Checker.Judges))
	judgeList := make([]*domain.Judge, 0, len(cfg.Checker.Judges))

	for _, judge := range cfg.Checker.Judges {
		if config.IsWebsiteBlocked(judge.URL) {
			log.Info("Skipping default judge because website is blocked", "url", judge.URL)
			continue
		}

		entry := &domain.JudgeWithRegex{
			Judge: &domain.Judge{
				FullString: judge.URL,
			},
			Regex: judge.Regex,
		}

		judgeList = append(judgeList, entry.Judge)
		judgesWithRegex = append(judgesWithRegex, entry)

		err := entry.Judge.SetUp()
		if err != nil {
			log.Error("Error setting up judge", "error", err)
		}
		entry.Judge.UpdateIp()
	}

	if len(judgesWithRegex) == 0 {
		log.Info("No default judges added; all entries were blocked or missing")
		return
	}

	jwr := judgestore.GetJudgesRegexFromString(judgeList) // Get ids
	if len(jwr) == 0 {
		err := judgestore.AddJudges(judgeList) // Sets id too
		if err != nil {
			judgestore.GetJudgesFromString(judgeList) // Sets id if not added judgeList
		}

		for i, judge := range judgeList {
			setUpAndUpdateJudgeIp(judge)
			judgesWithRegex[i].Judge = judge
		}
	} else {
		judgesWithRegex = jwr

		for _, judge := range judgesWithRegex {
			setUpAndUpdateJudgeIp(judge.Judge)
		}
	}

	err := judgestore.AddWorkspaceJudgesRelation(workspaces, judgesWithRegex)
	if err != nil {
		// Keep the historical log message for existing log consumers.
		log.Error("Error adding user judgeList to database", "error", err)
	} else {
		judgesNonPointer := make([]domain.JudgeWithRegex, len(judgesWithRegex))
		for i, j := range judgesWithRegex {
			judgesNonPointer[i] = *j
		}

		judges.AddJudgesToWorkspaces(support.GetWorkspaceIDsFromList(workspaces), judgesNonPointer)
	}
}

func addJudgeRelationsToCache() {
	workspaceJudges, jwr := judgestore.GetAllWorkspaceJudgeRelations()

	for _, workspaceJudge := range workspaceJudges {
		for _, judge := range jwr {
			if workspaceJudge.JudgeID == judge.Judge.ID {
				if config.IsWebsiteBlocked(judge.Judge.FullString) {
					log.Info("Skipping cached judge because website is blocked", "url", judge.Judge.FullString, "workspace_id", workspaceJudge.WorkspaceID)
					continue
				}
				judges.AddWorkspaceJudge(workspaceJudge.WorkspaceID, judge.Judge, judge.Regex)
			}
		}
	}
}

func setUpAndUpdateJudgeIp(judge *domain.Judge) {
	judge.SetUp()
	judge.UpdateIp()
}
