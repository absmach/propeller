package actions

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestReceiptRevision(t *testing.T) {
	t.Parallel()
	id := uuid.NewString()
	insert := write{Op: create}
	change := write{Op: update, ID: id, ExpectedRevision: 7}
	for _, tc := range []struct {
		fields           string
		created, updated bool
	}{
		{"", true, false},
		{`,"revision":1`, true, false},
		{`,"revision":8`, false, true},
		{`,"revision":7`, false, false},
		{`,"revision":0`, false, false},
		{`,"revision":null`, false, false},
		{`,"revision":"1"`, false, false},
		{`,"revision":{}`, false, false},
	} {
		var item receipt
		require.NoError(t, json.Unmarshal([]byte(`{"id":"`+id+`"`+tc.fields+`}`), &item))
		require.Equal(t, tc.created, item.confirms(insert), tc.fields)
		require.Equal(t, tc.updated, item.confirms(change), tc.fields)
	}
	require.False(t, receipt{ID: uuid.NewString(), Revision: literal(8)}.confirms(change))
	require.False(t, receipt{}.confirms(insert))
}

func TestConflictEvidence(t *testing.T) {
	t.Parallel()
	const moved = `{"code":"CONFLICT","error":"write 3: the record changed since you read it: it is at revision 2 now","revision":2}`
	require.Equal(t, &revisionConflict{index: 3, revision: 2}, movedRecord(strings.NewReader(moved)))
	for _, body := range []string{
		`{"code":"CONFLICT","error":"already exists"}`,
		`{"code":"CONFLICT","error":"write 0: this time is taken"}`,
		`{"code":"CONFLICT","error":"write 0: changed","revision":0}`,
		`{"code":"CONFLICT","error":"write 0: changed","revision":2,"revision":3}`,
		strings.Replace(moved, "CONFLICT", "OTHER", 1),
		strings.Replace(moved, "write 3", "write -1", 1),
		strings.Replace(moved, "write 3", "write 03", 1),
		strings.Replace(moved, "write 3", "write 100", 1),
		strings.Replace(moved, "write 3", "record 3", 1),
		moved + strings.Repeat(" ", 4096),
		moved + "extra",
	} {
		require.Nil(t, movedRecord(strings.NewReader(body)))
	}
}
