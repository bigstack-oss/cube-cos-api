package ingest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func value(t *testing.T, doc bson.D, key string) any {
	t.Helper()
	for _, e := range doc {
		if e.Key == key {
			return e.Value
		}
	}

	t.Fatalf("no %q in %v", key, doc)
	return nil
}

func TestHexSdkLineTakesTheServerTime(t *testing.T) {
	now := time.Date(2026, 12, 4, 8, 0, 0, 123456789, time.UTC)
	line := `audit,node=cc1,usr=root,pcmd=bash cmd="health_ceph_check",pid=42i,ppid=41i`

	records, refused := Parse([]byte(line), time.Nanosecond, now)
	require.Empty(t, refused)
	require.Len(t, records, 1)

	r := records[0]
	require.Equal(t, "audit", r.Collection)
	require.Equal(t, line, r.Line)
	require.Equal(t, now, value(t, r.Doc, "time"))
	require.Equal(t, "cc1", value(t, r.Doc, "node"))
	require.Equal(t, "health_ceph_check", value(t, r.Doc, "cmd"))
	require.Equal(t, int64(42), value(t, r.Doc, "pid"))
	require.NotNil(t, value(t, r.Doc, "_id"))
}

func TestLogstashLineKeepsItsMillisecondTime(t *testing.T) {
	line := `system,category=SRV,severity=W,key=SRV00001W message="ceph is degraded",metadata="{}" 1796368124123`

	records, refused := Parse([]byte(line), time.Millisecond, time.Now())
	require.Empty(t, refused)
	require.Len(t, records, 1)
	require.Equal(t, time.UnixMilli(1796368124123), value(t, records[0].Doc, "time"))
}

func TestBadLinesCostOnlyThemselves(t *testing.T) {
	body := "health,component=ceph,node=cc1,code=0 description=\"ok\"\n" +
		"health,component=ceph description=\n" +
		"cpu,host=cc1 usage=1\n" +
		"\n# a comment\r\n" +
		"host,category=HOS,key=HOS00001W message=\"cpu high\"\r\n"

	records, refused := Parse([]byte(body), time.Nanosecond, time.Now())
	require.Len(t, records, 2)
	require.Equal(t, "health", records[0].Collection)
	require.Equal(t, "host", records[1].Collection)
	require.Equal(t, `host,category=HOS,key=HOS00001W message="cpu high"`, records[1].Line)

	require.Len(t, refused, 2)
	require.Contains(t, refused[0].Error(), "line 2")
	require.Contains(t, refused[1].Error(), `measurement "cpu" is not an event class`)
}

func TestKeysStayQueryable(t *testing.T) {
	line := `system,code=1,attr.name=x,$set=y code=2i,big=18446744073709551615u,small=7u`

	records, refused := Parse([]byte(line), time.Nanosecond, time.Now())
	require.Empty(t, refused)

	doc := records[0].Doc
	require.Equal(t, "1", value(t, doc, "code"))
	require.Equal(t, int64(2), value(t, doc, "code_1"))
	require.Equal(t, "x", value(t, doc, "attr_name"))
	require.Equal(t, "y", value(t, doc, "_set"))
	require.Equal(t, float64(18446744073709551615), value(t, doc, "big"))
	require.Equal(t, int64(7), value(t, doc, "small"))
}

func TestReservedKeysAreRefused(t *testing.T) {
	for _, line := range []string{
		`audit,_id=1 cmd="x"`,
		`audit cmd="x",_id="1"`,
		`audit cmd="x",time=1i`,
	} {
		records, refused := Parse([]byte(line), time.Nanosecond, time.Now())
		require.Empty(t, records, line)
		require.Len(t, refused, 1, line)
	}
}

func TestPrecisions(t *testing.T) {
	for value, want := range map[string]string{"": "ns", "n": "ns", "ns": "ns", "u": "u", "us": "u", "ms": "ms", "s": "s", "m": "m", "h": "h"} {
		_, name, err := ParsePrecision(value)
		require.NoError(t, err, value)
		require.Equal(t, want, name, value)
	}

	_, _, err := ParsePrecision("d")
	require.Error(t, err)
}
