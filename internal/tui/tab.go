package tui

// tabView is one tab: its columns and its own keys. A tab also implements
// either fetchedTab or statusTab, saying where its rows come from, and may
// implement openTab and captionTab.
type tabView interface {
	name() string
	columns() []column
	keys() []action
	// empty is shown in place of rows when there are none.
	empty() string
}

// fetchedTab loads its rows with a request of its own on every poll.
type fetchedTab interface {
	// fetch returns that request, built from the tab's current filters so
	// it can run off the UI loop. st is nil until the first status poll.
	fetch(st *serverStatus) func(*client) ([]row, error)
}

// statusTab builds its rows from the status poll.
type statusTab interface {
	fromStatus(st *serverStatus) []row
}

// openTab shows a detail view for a row on enter.
type openTab interface {
	open(r row) *detail
}

// captionTab describes the tab's own filter above the table.
type captionTab interface {
	caption(st *serverStatus) string
}

// tabState is a tab with its table and the bookkeeping for its requests.
type tabState struct {
	view tabView
	grid table
	// gen is bumped whenever the rows asked for change (a new filter, a
	// forced refresh), so an answer to an older request is dropped.
	gen     int
	loading bool
	err     error
}

func newTabState(view tabView) *tabState {
	return &tabState{view: view, grid: table{cols: view.columns()}}
}

// tabs is every tab in key order (1–9, then 0; the rest by tab/arrows); the
// Invocations tab must stay first, as the jumps to an invocation rely on it.
func tabs() []*tabState {
	views := []tabView{
		&invocationsTab{},
		functionsTab{},
		queuesTab{},
		schedulesTab{},
		&outboxTab{},
		inboxTab{},
		&hubspotTab{},
		stripeTab{},
		eventsTab{},
		scenariosTab{},
		fragmentTab{},
		increaseTab{},
		tracesTab{},
		replayTab{},
		hooksTab{},
		egressTab{},
	}
	out := make([]*tabState, len(views))
	for i, v := range views {
		out[i] = newTabState(v)
	}
	return out
}
