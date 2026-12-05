package minilog

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
)

// OTLP/JSON file sink. One line is one ExportLogsServiceRequest with one
// log record, the shape the OpenTelemetry Collector otlpjsonfile receiver
// reads as is. No SDK, no network. Names follow the OTel Logs Data Model
// and semantic conventions: code.file.path, code.line.number,
// service.name, service.version, service.instance.id, host.name.
// Trace and span ids are reserved: we omit them.

const (
	otlpScope = "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	// ServiceName is the OTel service.name of every minimega binary.
	ServiceName = "minimega"
)

type otlpValue struct {
	String *string  `json:"stringValue,omitempty"`
	Int    *string  `json:"intValue,omitempty"` // 64-bit ints are strings in OTLP/JSON
	Bool   *bool    `json:"boolValue,omitempty"`
	Double *float64 `json:"doubleValue,omitempty"`
}

type otlpAttr struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

type otlpRecord struct {
	Time   string     `json:"timeUnixNano"`
	Number int        `json:"severityNumber"`
	Text   string     `json:"severityText"`
	Body   otlpValue  `json:"body"`
	Attrs  []otlpAttr `json:"attributes,omitempty"`
}

func strVal(s string) otlpValue { return otlpValue{String: &s} }

func intVal(n int64) otlpValue {
	s := strconv.FormatInt(n, 10)
	return otlpValue{Int: &s}
}

// slogVal converts a field to an OTLP value. Unusual kinds become strings.
func slogVal(v slog.Value) otlpValue {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindInt64:
		return intVal(v.Int64())
	case slog.KindUint64:
		if u := v.Uint64(); u <= 1<<63-1 {
			return intVal(int64(u))
		}
	case slog.KindBool:
		b := v.Bool()
		return otlpValue{Bool: &b}
	case slog.KindFloat64:
		if f := v.Float64(); f == f && f-f == 0 { // not NaN or Inf
			return otlpValue{Double: &f}
		}
	}
	return strVal(v.String())
}

// Resource is what describes the process that writes the log.
type otlpResource struct {
	host     string
	instance string
	exe      string
}

type otlpSink struct {
	w      io.Writer
	res    otlpResource
	prefix atomic.Pointer[[]byte]
}

var serviceVersion atomic.Pointer[string]

// SetServiceVersion sets service.version. Call it before Init, or an open
// OTLP sink is updated now.
func SetServiceVersion(v string) {
	serviceVersion.Store(&v)
	if s := getSink("otlp"); s != nil {
		s.ot.rebuild()
	}
}

func (o *otlpSink) rebuild() {
	attrs := []otlpAttr{{"service.name", strVal(ServiceName)}}
	if v := serviceVersion.Load(); v != nil && *v != "" {
		attrs = append(attrs, otlpAttr{"service.version", strVal(*v)})
	}
	attrs = append(attrs, otlpAttr{"service.instance.id", strVal(o.res.instance)})
	if o.res.host != "" {
		attrs = append(attrs, otlpAttr{"host.name", strVal(o.res.host)})
	}
	if o.res.exe != "" {
		attrs = append(attrs, otlpAttr{"process.executable.name", strVal(o.res.exe)})
	}
	ra, _ := json.Marshal(attrs)
	scope, _ := json.Marshal(otlpScope)
	p := []byte(`{"resourceLogs":[{"resource":{"attributes":` + string(ra) +
		`},"scopeLogs":[{"scope":{"name":` + string(scope) + `},"logRecords":[`)
	o.prefix.Store(&p)
}

func newOTLPSink(w io.Writer, res otlpResource) *sink {
	o := &otlpSink{w: w, res: res}
	o.rebuild()
	return &sink{kind: kindOTLP, ot: o}
}

func (o *otlpSink) write(r *rec) {
	v := r.view()
	rec := otlpRecord{
		Time:   strconv.FormatInt(v.t.UnixNano(), 10),
		Number: otelSeverity(r.level),
		Text:   levelName(r.level),
		Body:   strVal(v.msg),
	}
	if v.path != "" {
		rec.Attrs = append(rec.Attrs,
			otlpAttr{"code.file.path", strVal(v.path)},
			otlpAttr{"code.line.number", intVal(int64(v.line))})
	}
	if v.comp != "" {
		rec.Attrs = append(rec.Attrs, otlpAttr{"minimega.component", strVal(v.comp)})
	}
	if v.node != "" {
		rec.Attrs = append(rec.Attrs, otlpAttr{"minimega.node", strVal(v.node)})
	}
	for _, a := range r.attrs {
		rec.Attrs = append(rec.Attrs, otlpAttr{otlpKey(a.Key), slogVal(a.Value)})
	}
	if r.repeated > 0 {
		rec.Attrs = append(rec.Attrs, otlpAttr{"minimega.log.repeated", intVal(int64(r.repeated))})
	}
	if v.origin != "" {
		rec.Attrs = append(rec.Attrs, otlpAttr{"minimega.origin_level", strVal(v.origin)})
	}

	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line := append(append(append([]byte(nil), *o.prefix.Load()...), b...), "]}]}]}\n"...)
	o.w.Write(line)
}

func otlpKey(k string) string {
	switch k {
	case "vm":
		return "minimega.vm.name"
	case "ns":
		return "minimega.namespace"
	}
	return "minimega." + k
}

// instanceID is made once: service.instance.id must not change while the
// process runs, even when the file is reopened.
var instanceID = sync.OnceValue(newInstanceID)

func newInstanceID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// AddOTLP logs OTLP/JSON lines to path. A second call with the same path
// reopens the file.
func AddOTLP(path string) error {
	host, _ := os.Hostname()
	res := otlpResource{host: host, instance: instanceID(), exe: filepath.Base(os.Args[0])}
	return addFileSink("otlp", path, func(w io.Writer) *sink { return newOTLPSink(w, res) })
}

// DelOTLP stops the OTLP sink and closes its file.
func DelOTLP() error { return delFileSink("otlp") }

// OTLPPath is the OTLP file, or "" when off.
func OTLPPath() string { return filePath("otlp") }
