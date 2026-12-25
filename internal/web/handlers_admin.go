package web

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/explorer"
)

const adminDefaultCommand = "{\n  \"ping\": 1\n}"

// adminOnly is a defensive re-check of the middleware admin gate.
func (s *Server) adminOnly(w http.ResponseWriter, r *http.Request) bool {
	if u := s.user(r); u == nil || !u.IsAdmin() {
		s.fail(w, r, http.StatusForbidden, "Only the administrator can access this page.")
		return false
	}
	return true
}

// adminConnCrumbs builds "Connections / <conn> / <page>" for connection-scoped admin pages.
func (s *Server) adminConnCrumbs(r *http.Request, page string) []Crumb {
	c := s.conn(r)
	return []Crumb{{Label: "Connections", URL: "/"}, {Label: c.Name, URL: connURL(c.ID)}, {Label: page}}
}

// ---- users list ----

type adminUserRow struct {
	User   auth.User
	Self   bool
	Admin  bool
	Groups []string // group names
}

type adminUsersData struct {
	Users    []adminUserRow
	Disabled int
	Groups   int
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	groups := s.store.ListGroups()
	names := make(map[string]string, len(groups))
	for _, g := range groups {
		names[g.ID] = g.Name
	}
	users := s.store.ListUsers()
	me := s.user(r)
	data := adminUsersData{Users: make([]adminUserRow, 0, len(users)), Groups: len(groups)}
	for _, u := range users {
		row := adminUserRow{User: u, Self: u.ID == me.ID, Admin: u.IsAdmin()}
		if u.Disabled {
			data.Disabled++
		}
		for _, id := range u.Groups {
			if n, ok := names[id]; ok {
				row.Groups = append(row.Groups, n)
			}
		}
		data.Users = append(data.Users, row)
	}
	s.render(w, r, http.StatusOK, "users", View{
		Title:    "Users",
		Subtitle: "The administrator has full access everywhere. Users get access through the groups you assign them.",
		Crumbs:   []Crumb{{Label: "Admin"}, {Label: "Users"}},
		Data:     data,
	})
}

// ---- user form ----

type adminGroupOption struct {
	ID, Name string
	Summary  []string // first two grants, human-readable
	More     int
}

type adminUserForm struct {
	IsNew    bool
	ID       string
	Username string
	Admin    bool     // editing the administrator account, which only offers a password change
	Groups   []string // selected group IDs
	Disabled bool
	User     *auth.User
	Error    string
	Options  []adminGroupOption
}

func (s *Server) renderUserForm(w http.ResponseWriter, r *http.Request, status int, f *adminUserForm) {
	if f.Error != "" {
		auditFrom(r).Error = f.Error
	}
	connNames := s.groupConnNames()
	for _, g := range s.store.ListGroups() {
		o := adminGroupOption{ID: g.ID, Name: g.Name}
		for i, gr := range g.Grants {
			if i == 2 {
				o.More = len(g.Grants) - 2
				break
			}
			o.Summary = append(o.Summary, grantText(gr, connNames))
		}
		f.Options = append(f.Options, o)
	}
	title, last := "New user", "New"
	if !f.IsNew {
		title, last = f.Username, f.Username
	}
	s.render(w, r, status, "user_form", View{
		Title:  title,
		Crumbs: []Crumb{{Label: "Admin"}, {Label: "Users", URL: "/admin/users"}, {Label: last}},
		Data:   f,
	})
}

// userAudit is the audit view of an account; it never includes the password hash.
type userAudit struct {
	Username string    `json:"username"`
	Role     auth.Role `json:"role"`
	Disabled bool      `json:"disabled"`
	Groups   []string  `json:"groups"`
}

func (s *Server) userAudit(u *auth.User) userAudit {
	names := []string{}
	for _, g := range s.store.ListGroups() {
		if slices.Contains(u.Groups, g.ID) {
			names = append(names, g.Name)
		}
	}
	return userAudit{Username: u.Username, Role: u.Role, Disabled: u.Disabled, Groups: names}
}

func adminReadForm(r *http.Request) *adminUserForm {
	return &adminUserForm{
		Username: strings.TrimSpace(r.PostFormValue("username")),
		Groups:   r.PostForm["groups"],
		Disabled: r.PostFormValue("disabled") != "",
	}
}

func (s *Server) adminValidateForm(f *adminUserForm) string {
	for _, id := range f.Groups {
		if _, err := s.store.GetGroup(id); err != nil {
			return "One of the selected groups no longer exists. Review the selection and save again."
		}
	}
	return ""
}

func adminIsUserError(err error) bool {
	for _, e := range []error{auth.ErrUsernameTaken, auth.ErrAdminProtected, auth.ErrWeakPassword, auth.ErrInvalidUsername} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

func (s *Server) adminLoadUser(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
	u, err := s.store.GetUser(r.PathValue("id"))
	if errors.Is(err, auth.ErrNotFound) {
		s.fail(w, r, http.StatusNotFound, "User not found.")
		return nil, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return nil, false
	}
	return u, true
}

func (s *Server) handleNewUser(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	s.renderUserForm(w, r, http.StatusOK, &adminUserForm{IsNew: true})
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Invalid form submission.")
		return
	}
	f := adminReadForm(r)
	f.IsNew = true
	rec := auditFrom(r)
	rec.Target, rec.Summary = f.Username, "Create user "+f.Username
	if f.Error = s.adminValidateForm(f); f.Error == "" {
		u, err := s.store.CreateUser(f.Username, r.PostFormValue("password"), f.Groups)
		if err == nil {
			after := s.userAudit(u)
			rec.Target, rec.After = u.Username, auditJSON(after)
			rec.Summary = "Created user " + u.Username + " with no groups"
			if len(after.Groups) > 0 {
				rec.Summary = "Created user " + u.Username + " in groups: " + strings.Join(after.Groups, ", ")
			}
			s.flashRedirect(w, r, "/admin/users", "success", fmt.Sprintf("User %s created.", f.Username))
			return
		}
		if !adminIsUserError(err) {
			s.serverError(w, r, err)
			return
		}
		f.Error = userMessage(err)
	}
	s.renderUserForm(w, r, http.StatusUnprocessableEntity, f)
}

func (s *Server) handleEditUser(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	u, ok := s.adminLoadUser(w, r)
	if !ok {
		return
	}
	s.renderUserForm(w, r, http.StatusOK, &adminUserForm{
		ID:       u.ID,
		Username: u.Username,
		Admin:    u.IsAdmin(),
		Groups:   u.Groups,
		Disabled: u.Disabled,
		User:     u,
	})
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	u, ok := s.adminLoadUser(w, r)
	if !ok {
		return
	}
	rec := auditFrom(r)
	rec.Target, rec.Summary = u.Username, "Update user "+u.Username
	// The store only refuses to disable the administrator; groups must not be assigned to it either.
	if u.IsAdmin() {
		s.flashRedirect(w, r, "/admin/users/"+u.ID, "error", "The administrator always has full access; only its password can be changed.")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Invalid form submission.")
		return
	}
	f := adminReadForm(r)
	f.ID, f.Username, f.User = u.ID, u.Username, u
	before := s.userAudit(u)
	if f.Error = s.adminValidateForm(f); f.Error == "" {
		err := s.store.UpdateUser(u.ID, f.Groups, f.Disabled)
		if err == nil {
			updated, err := s.store.GetUser(u.ID)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			after := s.userAudit(updated)
			changes := listChanges("groups", before.Groups, after.Groups)
			if before.Disabled != after.Disabled {
				if after.Disabled {
					changes = append(changes, "disabled the account")
				} else {
					changes = append(changes, "enabled the account")
				}
			}
			rec.Before, rec.After = auditJSON(before), auditJSON(after)
			rec.Summary = "Updated user " + u.Username + ": " + cmp.Or(strings.Join(changes, "; "), "no changes")
			s.flashRedirect(w, r, "/admin/users", "success", fmt.Sprintf("Saved changes to %s.", u.Username))
			return
		}
		if !adminIsUserError(err) {
			s.serverError(w, r, err)
			return
		}
		f.Error = userMessage(err)
	}
	s.renderUserForm(w, r, http.StatusUnprocessableEntity, f)
}

func (s *Server) handleSetUserPassword(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	u, ok := s.adminLoadUser(w, r)
	if !ok {
		return
	}
	rec := auditFrom(r)
	rec.Target = u.Username
	// Resetting your own password here would end your own session; the account page handles that flow.
	if u.ID == s.user(r).ID {
		rec.Failed, rec.Error = true, "Not done: your own password is changed from the account page"
		s.flashRedirect(w, r, "/account", "info", "Change your own password from your account page.")
		return
	}
	back := "/admin/users/" + u.ID
	if err := s.store.SetPassword(u.ID, r.PostFormValue("password")); err != nil {
		if errors.Is(err, auth.ErrWeakPassword) {
			s.flashRedirect(w, r, back, "error", userMessage(err))
			return
		}
		s.serverError(w, r, err)
		return
	}
	rec.Summary = "Reset the password of " + u.Username + " and signed them out"
	s.flashRedirect(w, r, back, "success", fmt.Sprintf("Password reset. %s was signed out of all sessions.", u.Username))
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	u, ok := s.adminLoadUser(w, r)
	if !ok {
		return
	}
	rec := auditFrom(r)
	rec.Target, rec.Summary = u.Username, "Delete user "+u.Username
	before := s.userAudit(u)
	if err := s.store.DeleteUser(u.ID); err != nil {
		if errors.Is(err, auth.ErrAdminProtected) {
			s.flashRedirect(w, r, "/admin/users/"+u.ID, "error", userMessage(err))
			return
		}
		s.serverError(w, r, err)
		return
	}
	rec.Before, rec.Summary = auditJSON(before), "Deleted user "+u.Username
	s.flashRedirect(w, r, "/admin/users", "success", fmt.Sprintf("User %s deleted.", u.Username))
}

// ---- server status ----

type adminCounter struct {
	Name  string
	Count int64
	Pct   float64 // share of all counted operations, for the inline bar
}

type adminServerData struct {
	Info       *explorer.ServerInfo
	Uptime     string
	ConnTotal  int64
	ConnPct    string
	ConnBar    []bool
	Counters   []adminCounter
	StatusJSON string
	StatusErr  string
}

func adminUptime(d time.Duration) string {
	mins := int64(d / time.Minute)
	days, hours, m := mins/(24*60), mins/60%24, mins%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh %dm", days, hours, m)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, m)
	default:
		return fmt.Sprintf("%dm", m)
	}
}

func (s *Server) handleServer(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	ex := s.exp(r)
	info, err := ex.ServerInfo(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := adminServerData{Info: info, ConnTotal: info.Connections + info.AvailableConnections, ConnBar: make([]bool, 24)}
	if info.Uptime > 0 {
		d.Uptime = adminUptime(info.Uptime)
	}
	if d.ConnTotal > 0 {
		ratio := float64(info.Connections) / float64(d.ConnTotal)
		d.ConnPct = fmt.Sprintf("%.1f%%", ratio*100)
		// Light at least one segment whenever any connection is open so the bar never looks idle.
		lit := max(int(ratio*float64(len(d.ConnBar))+0.5), min(int(info.Connections), 1))
		for i := range min(lit, len(d.ConnBar)) {
			d.ConnBar[i] = true
		}
	}
	var total int64
	for k, v := range info.Opcounters {
		d.Counters = append(d.Counters, adminCounter{Name: k, Count: v})
		total += v
	}
	slices.SortFunc(d.Counters, func(a, b adminCounter) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name))
	})
	if total > 0 {
		for i := range d.Counters {
			d.Counters[i].Pct = float64(d.Counters[i].Count) * 100 / float64(total)
		}
	}
	if d.StatusJSON, err = ex.ServerStatusJSON(r.Context()); err != nil {
		d.StatusErr = userMessage(err)
	}
	s.render(w, r, http.StatusOK, "server", View{
		Title:    "Server status",
		Subtitle: fmt.Sprintf("MongoDB %s on %s", info.Version, cmp.Or(info.Host, s.conn(r).Name)),
		Crumbs:   s.adminConnCrumbs(r, "Server status"),
		Data:     d,
	})
}

// ---- current operations ----

type adminOpsData struct {
	Ops    []explorer.Op
	Idle   bool
	Active int
}

func (s *Server) handleOps(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	idle := r.URL.Query().Get("idle") == "1"
	ops, err := s.exp(r).CurrentOps(r.Context(), idle)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := adminOpsData{Ops: ops, Idle: idle}
	for _, op := range ops {
		if op.Active {
			d.Active++
		}
	}
	s.render(w, r, http.StatusOK, "ops", View{
		Title:    "Current operations",
		Subtitle: "Killing an operation interrupts it on the server. Use with care.",
		Crumbs:   s.adminConnCrumbs(r, "Current operations"),
		Data:     d,
	})
}

func (s *Server) handleKillOp(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	back := connURL(s.connID(r)) + "/ops"
	if r.PostFormValue("idle") == "1" {
		back += "?idle=1"
	}
	opid := strings.TrimSpace(r.PostFormValue("opid"))
	auditFrom(r).Target = opid
	if opid == "" {
		s.flashRedirect(w, r, back, "error", "Missing operation id.")
		return
	}
	if err := s.exp(r).KillOp(r.Context(), opid); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	s.flashRedirect(w, r, back, "success", fmt.Sprintf("Kill signal sent to operation %s.", opid))
}

// ---- command shell ----

type adminShellCmd struct{ Label, Text string }

var adminShellCommands = func() []adminShellCmd {
	names := []string{"ping", "buildInfo", "serverStatus", "dbStats", "listCollections", "hostInfo",
		"connectionStatus", "currentOp", "getCmdLineOpts", "replSetGetStatus"}
	cmds := make([]adminShellCmd, len(names))
	for i, n := range names {
		cmds[i] = adminShellCmd{Label: n, Text: fmt.Sprintf("{\n  %q: 1\n}", n)}
	}
	return cmds
}()

type adminShellData struct {
	DB        string
	Command   string
	Databases []string
	Commands  []adminShellCmd
	Ran       bool
	Result    string
	Error     string
	Took      time.Duration
}

func (s *Server) handleShell(w http.ResponseWriter, r *http.Request) {
	if !s.adminOnly(w, r) {
		return
	}
	ex := s.exp(r)
	d := adminShellData{DB: "admin", Command: adminDefaultCommand, Commands: adminShellCommands}
	if db := strings.TrimSpace(r.URL.Query().Get("db")); db != "" {
		d.DB = db
	}
	if r.Method == http.MethodPost {
		d.DB = cmp.Or(strings.TrimSpace(r.PostFormValue("db")), "admin")
		d.Command = r.PostFormValue("command")
		rec := auditFrom(r)
		rec.Summary = d.Command
		if strings.TrimSpace(d.Command) == "" {
			d.Error = "Enter a command document, for example { \"ping\": 1 }."
		} else if err := explorer.ValidateDBName(d.DB); err != nil {
			d.Error = userMessage(err)
		} else {
			start := time.Now()
			res, err := ex.RunCommand(r.Context(), d.DB, d.Command)
			d.Took = time.Since(start)
			if err != nil {
				d.Error = userMessage(err)
			} else {
				d.Ran, d.Result = true, res
			}
		}
		// The page shows errors inline with status 200.
		rec.Failed, rec.Error = d.Error != "", d.Error
	}
	// Listing errors only shrink the picker; the command itself reports real failures.
	if dbs, err := ex.ListDatabases(r.Context()); err == nil {
		for _, db := range dbs {
			d.Databases = append(d.Databases, db.Name)
		}
	}
	for _, name := range []string{"admin", d.DB} {
		if !slices.Contains(d.Databases, name) {
			d.Databases = append(d.Databases, name)
		}
	}
	slices.Sort(d.Databases)
	c := s.conn(r)
	s.render(w, r, http.StatusOK, "shell", View{
		Title:    "Command shell",
		Subtitle: "Run database commands against " + c.Name + ".",
		Crumbs:   s.adminConnCrumbs(r, "Shell"),
		Data:     d,
	})
}
