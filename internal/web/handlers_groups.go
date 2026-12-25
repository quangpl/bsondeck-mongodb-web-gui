package web

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
)

// groupAdmin is a defensive re-check of the middleware admin gate.
func (s *Server) groupAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !s.user(r).IsAdmin() {
		s.fail(w, r, http.StatusForbidden, "This page is only available to the administrator.")
		return false
	}
	return true
}

// groupConnNames maps connection IDs to display names for grant summaries.
func (s *Server) groupConnNames() map[string]string {
	conns := s.store.ListConnections()
	names := make(map[string]string, len(conns))
	for _, c := range conns {
		names[c.ID] = c.Name
	}
	return names
}

var grantRoleLabels = func() map[auth.DBRole]string {
	labels := map[auth.DBRole]string{}
	for _, ri := range auth.DBRoles() {
		labels[ri.Role] = ri.Label
	}
	return labels
}()

// grantText is the one-line summary of a grant, with wildcards spelled out.
func grantText(g auth.Grant, conns map[string]string) string {
	conn := "All connections"
	if g.Conn != "*" {
		conn = cmp.Or(conns[g.Conn], "Removed connection")
	}
	db := g.DB
	if db == "*" {
		db = "All databases"
	}
	text := cmp.Or(grantRoleLabels[g.Role], string(g.Role)) + " · " + conn + " › " + db
	if g.Collection != "" {
		text += " › " + g.Collection
	}
	return text
}

// ---- groups list ----

const (
	groupSummaryLines = 3
	groupAvatars      = 4
)

type groupRow struct {
	Group       auth.Group
	Summary     []string
	More        int
	Avatars     []auth.User
	MemberCount int
	ExtraAvatar int
}

type groupsData struct {
	Groups      []groupRow
	Assigned    int // distinct users in at least one group
	Connections int
}

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	if !s.groupAdmin(w, r) {
		return
	}
	groups := s.store.ListGroups()
	conns := s.groupConnNames()
	data := groupsData{Groups: make([]groupRow, 0, len(groups)), Connections: len(conns)}
	assigned := map[string]bool{}
	for _, g := range groups {
		members := s.store.GroupMembers(g.ID)
		row := groupRow{Group: g, MemberCount: len(members), Avatars: members[:min(len(members), groupAvatars)]}
		row.ExtraAvatar = len(members) - len(row.Avatars)
		for _, m := range members {
			assigned[m.ID] = true
		}
		for i, gr := range g.Grants {
			if i == groupSummaryLines {
				row.More = len(g.Grants) - groupSummaryLines
				break
			}
			row.Summary = append(row.Summary, grantText(gr, conns))
		}
		data.Groups = append(data.Groups, row)
	}
	data.Assigned = len(assigned)
	s.render(w, r, http.StatusOK, "groups", View{
		Title:    "Groups",
		Subtitle: "Bundle permissions once, then assign groups to users.",
		Crumbs:   []Crumb{{Label: "Admin"}, {Label: "Groups"}},
		Data:     data,
	})
}

// ---- group form ----

type groupMatrixRow struct {
	Action  auth.Action
	Allowed []bool
}

type groupForm struct {
	IsNew   bool
	ID      string
	Name    string
	Grants  []auth.Grant
	Error   string
	Group   *auth.Group // persisted group when editing (title, timestamps)
	Members []auth.User
	Conns   []auth.Connection
	Roles   []auth.RoleInfo
	Matrix  []groupMatrixRow
	Blank   auth.Grant
}

func groupMatrix(roles []auth.RoleInfo) []groupMatrixRow {
	actions := auth.AllActions()
	rows := make([]groupMatrixRow, 0, len(actions))
	for _, a := range actions {
		row := groupMatrixRow{Action: a, Allowed: make([]bool, len(roles))}
		for i, ri := range roles {
			row.Allowed[i] = slices.Contains(ri.Actions, a)
		}
		rows = append(rows, row)
	}
	return rows
}

func (s *Server) renderGroupForm(w http.ResponseWriter, r *http.Request, status int, f *groupForm) {
	if f.Error != "" {
		auditFrom(r).Error = f.Error
	}
	f.Roles = auth.DBRoles()
	f.Matrix = groupMatrix(f.Roles)
	f.Conns = s.store.ListConnections()
	f.Blank = auth.Grant{Conn: "*", DB: "*", Role: auth.DBRoleAll}
	title, last := "New group", "New"
	if f.Group != nil {
		title, last = f.Group.Name, f.Group.Name
		f.Members = s.store.GroupMembers(f.Group.ID)
	}
	s.render(w, r, status, "group_form", View{
		Title:  title,
		Crumbs: []Crumb{{Label: "Admin"}, {Label: "Groups", URL: "/admin/groups"}, {Label: last}},
		Data:   f,
	})
}

// groupReadForm reads the group form; grant_* are parallel arrays, one entry per editor row.
// Every submitted row was added by the admin, so an empty field means "all" and no row is skipped.
func groupReadForm(r *http.Request) *groupForm {
	f := &groupForm{Name: strings.TrimSpace(r.PostFormValue("name"))}
	conns, dbs, colls, roles := r.PostForm["grant_conn"], r.PostForm["grant_db"], r.PostForm["grant_coll"], r.PostForm["grant_role"]
	at := func(vals []string, i int) string {
		if i < len(vals) {
			return strings.TrimSpace(vals[i])
		}
		return ""
	}
	for i := range max(len(conns), len(dbs), len(colls), len(roles)) {
		g := auth.Grant{
			Conn:       cmp.Or(at(conns, i), "*"),
			DB:         cmp.Or(at(dbs, i), "*"),
			Collection: at(colls, i),
			Role:       cmp.Or(auth.DBRole(at(roles, i)), auth.DBRoleAll),
		}
		if g.Collection == "*" {
			g.Collection = ""
		}
		f.Grants = append(f.Grants, g)
	}
	return f
}

// validate reports the first invalid row by number so the admin can find it among many.
func (f *groupForm) validate(conns map[string]string) string {
	for i, g := range f.Grants {
		if g.Conn != "*" && conns[g.Conn] == "" {
			return fmt.Sprintf("Permission row %d: choose a connection (it may have been deleted).", i+1)
		}
		if err := auth.ValidateGrant(g); err != nil {
			return fmt.Sprintf("Permission row %d: %s", i+1, userMessage(err))
		}
	}
	return ""
}

// groupAudit is the audit view of a group.
type groupAudit struct {
	Name        string   `json:"name"`
	Permissions []string `json:"permissions"`
	Members     []string `json:"members"`
}

func (s *Server) groupAudit(g *auth.Group) groupAudit {
	conns := s.groupConnNames()
	a := groupAudit{Name: g.Name, Permissions: []string{}, Members: []string{}}
	for _, gr := range g.Grants {
		a.Permissions = append(a.Permissions, grantText(gr, conns))
	}
	for _, m := range s.store.GroupMembers(g.ID) {
		a.Members = append(a.Members, m.Username)
	}
	return a
}

func groupIsUserError(err error) bool {
	for _, e := range []error{auth.ErrInvalidName, auth.ErrNameTaken, auth.ErrInvalidGrant} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

func (s *Server) groupLoad(w http.ResponseWriter, r *http.Request) (*auth.Group, bool) {
	g, err := s.store.GetGroup(r.PathValue("id"))
	if err != nil {
		s.serverError(w, r, err)
		return nil, false
	}
	return g, true
}

func (s *Server) handleNewGroup(w http.ResponseWriter, r *http.Request) {
	if !s.groupAdmin(w, r) {
		return
	}
	s.renderGroupForm(w, r, http.StatusOK, &groupForm{IsNew: true})
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	if !s.groupAdmin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Invalid form submission.")
		return
	}
	f := groupReadForm(r)
	f.IsNew = true
	rec := auditFrom(r)
	rec.Target, rec.Summary = f.Name, "Create group "+f.Name
	if f.Error = f.validate(s.groupConnNames()); f.Error == "" {
		g, err := s.store.CreateGroup(f.Name, f.Grants)
		if err == nil {
			after := s.groupAudit(g)
			rec.Target, rec.After = g.Name, auditJSON(after)
			rec.Summary = "Created group " + g.Name + " with permissions: " + cmp.Or(strings.Join(after.Permissions, ", "), "none")
			s.flashRedirect(w, r, "/admin/groups", "success", fmt.Sprintf("Group %s created.", g.Name))
			return
		}
		if !groupIsUserError(err) {
			s.serverError(w, r, err)
			return
		}
		f.Error = userMessage(err)
	}
	s.renderGroupForm(w, r, http.StatusUnprocessableEntity, f)
}

func (s *Server) handleEditGroup(w http.ResponseWriter, r *http.Request) {
	if !s.groupAdmin(w, r) {
		return
	}
	g, ok := s.groupLoad(w, r)
	if !ok {
		return
	}
	s.renderGroupForm(w, r, http.StatusOK, &groupForm{
		ID:     g.ID,
		Name:   g.Name,
		Grants: g.Grants,
		Group:  g,
	})
}

func (s *Server) handleUpdateGroup(w http.ResponseWriter, r *http.Request) {
	if !s.groupAdmin(w, r) {
		return
	}
	g, ok := s.groupLoad(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Invalid form submission.")
		return
	}
	f := groupReadForm(r)
	f.ID, f.Group = g.ID, g
	rec := auditFrom(r)
	rec.Target, rec.Summary = g.Name, "Update group "+g.Name
	before := s.groupAudit(g)
	if f.Error = f.validate(s.groupConnNames()); f.Error == "" {
		err := s.store.UpdateGroup(g.ID, f.Name, f.Grants)
		if err == nil {
			updated, err := s.store.GetGroup(g.ID)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			after := s.groupAudit(updated)
			changes := listChanges("permissions", before.Permissions, after.Permissions)
			if before.Name != after.Name {
				changes = append([]string{"renamed from " + before.Name}, changes...)
			}
			rec.Target, rec.Before, rec.After = after.Name, auditJSON(before), auditJSON(after)
			rec.Summary = "Updated group " + after.Name + ": " + cmp.Or(strings.Join(changes, "; "), "no changes")
			s.flashRedirect(w, r, "/admin/groups", "success", fmt.Sprintf("Saved changes to %s.", f.Name))
			return
		}
		if !groupIsUserError(err) {
			s.serverError(w, r, err)
			return
		}
		f.Error = userMessage(err)
	}
	s.renderGroupForm(w, r, http.StatusUnprocessableEntity, f)
}

func (s *Server) handleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	if !s.groupAdmin(w, r) {
		return
	}
	g, ok := s.groupLoad(w, r)
	if !ok {
		return
	}
	rec := auditFrom(r)
	rec.Target, rec.Summary = g.Name, "Delete group "+g.Name
	before := s.groupAudit(g)
	if err := s.store.DeleteGroup(g.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	rec.Before = auditJSON(before)
	rec.Summary = fmt.Sprintf("Deleted group %s (%d members)", g.Name, len(before.Members))
	s.flashRedirect(w, r, "/admin/groups", "success", fmt.Sprintf("Group %s deleted.", g.Name))
}
