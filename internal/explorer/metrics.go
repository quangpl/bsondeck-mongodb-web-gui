package explorer

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Metrics is one serverStatus sample. Operation and network counters are cumulative
// since server start, so rates come from the difference between two samples.
type Metrics struct {
	At            time.Time `json:"at"`
	UptimeSecs    int64     `json:"uptimeSecs"`
	Insert        int64     `json:"insert"`
	Query         int64     `json:"query"`
	Update        int64     `json:"update"`
	Delete        int64     `json:"delete"`
	Getmore       int64     `json:"getmore"`
	Command       int64     `json:"command"`
	ConnCurrent   int64     `json:"connCurrent"`
	ConnAvailable int64     `json:"connAvailable"`
	MemResidentMB int64     `json:"memResidentMB"`
	MemVirtualMB  int64     `json:"memVirtualMB"`
	NetIn         int64     `json:"netIn"`
	NetOut        int64     `json:"netOut"`
	NetRequests   int64     `json:"netRequests"`
	ActiveReaders int64     `json:"activeReaders"`
	ActiveWriters int64     `json:"activeWriters"`
	QueuedReaders int64     `json:"queuedReaders"`
	QueuedWriters int64     `json:"queuedWriters"`
}

// Metrics samples serverStatus; it needs the serverStatus privilege.
func (e *Explorer) Metrics(ctx context.Context) (*Metrics, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ss, err := e.Client.Database("admin").RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Raw()
	if err != nil {
		return nil, asInputErr(err)
	}
	n := func(keys ...string) int64 { return toInt64(ss.Lookup(keys...)) }
	return &Metrics{
		At:            time.Now().UTC(),
		UptimeSecs:    n("uptime"),
		Insert:        n("opcounters", "insert"),
		Query:         n("opcounters", "query"),
		Update:        n("opcounters", "update"),
		Delete:        n("opcounters", "delete"),
		Getmore:       n("opcounters", "getmore"),
		Command:       n("opcounters", "command"),
		ConnCurrent:   n("connections", "current"),
		ConnAvailable: n("connections", "available"),
		MemResidentMB: n("mem", "resident"),
		MemVirtualMB:  n("mem", "virtual"),
		NetIn:         n("network", "bytesIn"),
		NetOut:        n("network", "bytesOut"),
		NetRequests:   n("network", "numRequests"),
		ActiveReaders: n("globalLock", "activeClients", "readers"),
		ActiveWriters: n("globalLock", "activeClients", "writers"),
		QueuedReaders: n("globalLock", "currentQueue", "readers"),
		QueuedWriters: n("globalLock", "currentQueue", "writers"),
	}, nil
}
