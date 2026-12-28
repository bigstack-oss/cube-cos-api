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
	require.Equal(t, "cpu high", value(t, records[1].Doc, "message"))

	require.Len(t, refused, 2)
	require.Contains(t, refused[0].Error(), "line 2")
	require.Contains(t, refused[1].Error(), `measurement "cpu" is not an event class`)
}

// The writers' lines as they are sent today. InfluxDB 1.x stores each of them, keeping the
// quotes inside its strings.
func TestQuotesInsideStringsAreReadAsInfluxDB1xReadsThem(t *testing.T) {
	kapacitor := `host,category=CPU,severity=W,key=CPU00002W,host=cc1 message="host "cc1" cpu usage 90% exceeds threshold 85%",metadata="{ "category": "cpu", "host": "cc1" }" 1796368124123456789`
	for _, c := range []struct{ line, key, want string }{
		// Kapacitor's alert templates (alert_host_cpu.tick)
		{kapacitor, "message", `host "cc1" cpu usage 90% exceeds threshold 85%`},
		{kapacitor, "metadata", `{ "category": "cpu", "host": "cc1" }`},
		// Logstash's kernel event mapper, whose metadata is JSON
		{`host,category=ETH,severity=I,key=ETH00001I message="the link of IF.1 of host cc1 is up",metadata="{"nic":"eth0","driver":"e1000e","host":"cc1"}" 1796269461000`,
			"metadata", `{"nic":"eth0","driver":"e1000e","host":"cc1"}`},
		// JSON's own escapes stay as they were written
		{`host,category=ETH,severity=I,key=ETH00002I message="x",metadata="{"msg":"a\nb","path":"c:\\tmp"}"`,
			"metadata", `{"msg":"a\nb","path":"c:\tmp"}`},
		// hex_sdk's health detail
		{`health,component=swift,node=cc1,code=1 description="swift is down",detail="[{"hostname":"cc1","ip":{"management":"10.1.0.1"}}];"`,
			"detail", `[{"hostname":"cc1","ip":{"management":"10.1.0.1"}}];`},
		// Logstash's hex event mapper escapes, and its lines read as before
		{`system,category=CLU,key=CLU00011I message="gate \"passed\"",metadata="{\"path\":\"c:\\tmp\"}"`,
			"metadata", `{"path":"c:\tmp"}`},
	} {
		records, refused := Parse([]byte(c.line), time.Nanosecond, time.Now())
		require.Empty(t, refused, c.line)
		require.Len(t, records, 1, c.line)
		require.Equal(t, c.want, value(t, records[0].Doc, c.key), c.line)
	}

	records, _ := Parse([]byte(kapacitor), time.Nanosecond, time.Now())
	require.Equal(t, "cc1", value(t, records[0].Doc, "host"))
	require.Equal(t, time.Unix(0, 1796368124123456789), value(t, records[0].Doc, "time"))
}

func TestQuotesThatDoNotPairUpAreRefused(t *testing.T) {
	// alert_host_cpu.tick's info template lacks a quote after "host:, and InfluxDB 1.x refuses
	// it too.
	line := `host,category=CPU,severity=I,key=CPU00001I,host=cc1 message="host "cc1" cpu usage 80% exceeds threshold 75%",metadata="{ "category": "cpu", "host: "cc1" }" 1796368124123456789`

	records, refused := Parse([]byte(line), time.Nanosecond, time.Now())
	require.Empty(t, records)
	require.Len(t, refused, 1)
}

func TestLinesWithoutInnerQuotesAreLeftAlone(t *testing.T) {
	for _, line := range []string{
		`audit,node=cc1,usr=root cmd="health_ceph_check",pid=42i`,
		`system,key=K message="a, b \"c\" d=e \\",n=1i,f=2.5,ok=true 1796368124123`,
		`host,tag=a\ b\"c x="y"`,
		`cpu usage=1`,
	} {
		require.Equal(t, line, string(escapeInnerQuotes([]byte(line))))
	}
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
	for value, want := range map[string]time.Duration{"": time.Nanosecond, "n": time.Nanosecond, "ns": time.Nanosecond,
		"u": time.Microsecond, "us": time.Microsecond, "ms": time.Millisecond, "s": time.Second, "m": time.Minute, "h": time.Hour} {
		unit, err := ParsePrecision(value)
		require.NoError(t, err, value)
		require.Equal(t, want, unit, value)
	}

	_, err := ParsePrecision("d")
	require.Error(t, err)
}
