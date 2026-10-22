package explorer

import (
	"context"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func (e *Explorer) RunCommand(ctx context.Context, db, command string) (string, error) {
	cmd, err := ParseDoc(command)
	if err != nil {
		return "", fieldInputErr("Command", err)
	}
	if len(cmd) == 0 {
		return "", &InputError{Msg: `Command is empty. Example: {"ping": 1}`}
	}
	if strings.TrimSpace(db) == "" {
		db = "admin"
	}
	raw, err := e.Client.Database(db).RunCommand(ctx, cmd).Raw()
	if err != nil {
		return "", asInputErr(err)
	}
	return ToJSON(raw, true), nil
}

type Op struct {
	OpID, Type, NS, Client, Desc, Command, Plan string
	SecsRunning                                 int64
	Active                                      bool
}

func (e *Explorer) CurrentOps(ctx context.Context, includeIdle bool) ([]Op, error) {
	pipeline := bson.A{
		bson.D{{Key: "$currentOp", Value: bson.D{
			{Key: "allUsers", Value: true},
			{Key: "idleConnections", Value: includeIdle},
		}}},
		bson.D{{Key: "$sort", Value: bson.D{{Key: "secs_running", Value: -1}}}},
	}
	cur, err := e.Client.Database("admin").Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	defer cur.Close(context.WithoutCancel(ctx))
	var ops []Op
	for cur.Next(ctx) {
		d := cur.Current
		op := Op{
			Type:        rawString(d, "type"),
			NS:          rawString(d, "ns"),
			Client:      rawString(d, "client"),
			Desc:        rawString(d, "desc"),
			Plan:        rawString(d, "planSummary"),
			SecsRunning: rawInt(d.Lookup("secs_running")),
		}
		if op.Client == "" {
			op.Client = rawString(d, "client_s")
		}
		if v := d.Lookup("opid"); !v.IsZero() {
			op.OpID = ToJSON(v, false)
		}
		op.Active, _ = d.Lookup("active").BooleanOK()
		if c, ok := d.Lookup("command").DocumentOK(); ok {
			op.Command = truncateRunes(ToJSON(c, false), 300)
		}
		ops = append(ops, op)
	}
	return ops, cur.Err()
}

func (e *Explorer) KillOp(ctx context.Context, opid string) error {
	if strings.TrimSpace(opid) == "" {
		return &InputError{Msg: "Operation id is required."}
	}
	d, err := ParseDoc(`{"op": ` + opid + `}`)
	if err != nil || len(d) != 1 || d[0].Key != "op" {
		return &InputError{Msg: "Invalid operation id."}
	}
	err = e.Client.Database("admin").RunCommand(ctx, bson.D{{Key: "killOp", Value: 1}, {Key: "op", Value: d[0].Value}}).Err()
	return asInputErr(err)
}

func (e *Explorer) ServerStatusJSON(ctx context.Context) (string, error) {
	raw, err := e.Client.Database("admin").RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Raw()
	if err != nil {
		return "", err
	}
	return ToJSON(raw, true), nil
}
