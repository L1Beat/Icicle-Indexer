package l1fees

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReplay(t *testing.T) {
	ev := func(id string, t int64, kind Kind, seconds uint64) Event {
		return Event{ValidationID: id, Time: t, Kind: kind, Amount: seconds * Rate}
	}
	got := Replay([]Event{
		ev("dry", 100, Initial, 50), ev("dry", 500, TopUp, 10), ev("dry", 505, TopUp, 10), // runs out, then two top-ups that join
		ev("removed", 100, Initial, 1000), ev("removed", 130, Removal, 0), ev("removed", 200, TopUp, 5), // a disabled validator can be topped up
		ev("running", 900, Initial, 1000),
		{ValidationID: "tiny", Time: 100, Amount: 1}, ev("tiny", 300, TopUp, 7), // starts with 1 nAVAX, like some real ones
		// The rest of 9 nAVAX is not refunded: it was gone before the removal.
		{ValidationID: "rest", Time: 100, Amount: 2*Rate + 9}, ev("rest", 110, Removal, 0),
	}, 1000)
	history := map[string][]uint64{}
	for i, v := range got {
		for _, e := range v.History {
			require.Equal(t, v.ValidationID, e.ValidationID)
			history[v.ValidationID] = append(history[v.ValidationID], e.Amount)
		}
		got[i].History = nil
	}
	require.Equal(t, map[string][]uint64{
		"dry":     {50 * Rate, 10 * Rate, 10 * Rate},
		"removed": {1000 * Rate, 970 * Rate, 5 * Rate}, // the refund is worked out
		"running": {1000 * Rate},
		"tiny":    {1, 7 * Rate},
		"rest":    {2*Rate + 9}, // no refund
	}, history)
	require.Equal(t, []Validator{
		{ValidationID: "dry", InitialDeposit: 50 * Rate, TopUps: 20 * Rate, Deposits: 3, Spans: []Span{{100, 150}, {500, 520}}},
		{ValidationID: "removed", InitialDeposit: 1000 * Rate, TopUps: 5 * Rate, Refunded: 970 * Rate, Deposits: 2, Spans: []Span{{100, 130}, {200, 205}}},
		{ValidationID: "running", InitialDeposit: 1000 * Rate, Balance: 900 * Rate, Deposits: 1, Spans: []Span{{900, 1000}}},
		{ValidationID: "tiny", InitialDeposit: 1, TopUps: 7 * Rate, Deposits: 2, Spans: []Span{{300, 307}}},
		{ValidationID: "rest", InitialDeposit: 2*Rate + 9, Deposits: 1, Spans: []Span{{100, 102}}},
	}, got)
	var fees []uint64
	for _, v := range got {
		fees = append(fees, v.Fees())
	}
	require.Equal(t, []uint64{70 * Rate, 35 * Rate, 100 * Rate, 7*Rate + 1, 2*Rate + 9}, fees)
}

func TestEachDay(t *testing.T) {
	var days []string
	Span{From: secondsPerDay - 10, To: 2*secondsPerDay + 5}.EachDay(func(day time.Time, seconds uint64) {
		days = append(days, fmt.Sprint(day.Format(time.DateOnly), " ", seconds))
	})
	require.Equal(t, []string{"1970-01-01 10", "1970-01-02 86400", "1970-01-03 5"}, days)
}
