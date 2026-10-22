package web

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/quangpl/mongoview/internal/auth"
)

// groupAdmin is a defensive re-check of the middleware admin gate.
func (s *Server) groupAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !s.user(r).IsAdmin() {
		s.fail(w, r, http.StatusForbidden, "This page is only available to administrators.")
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

func groupGrantText(g auth.Grant, conns map[string]string) string {
	conn := "All connections"
	if g.Conn != "*" {
		if conn = conns[g.Conn]; conn == "" {
			conn = g.Conn
		}
	}
	text := string(g.Role) + " · " + conn + " › " + g.DB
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
			row.Summary = append(row.Summary, groupGrantText(gr, conns))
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
	IsNew       bool
	ID          string
	Name        string
	Description string
	Grants      []auth.Grant
	Error       string
	Group       *auth.Group // persisted group when editing (title, timestamps)
	Members     []auth.User
	Conns       []auth.Connection
	Roles       []auth.RoleInfo
	Matrix      []groupMatrixRow
	Blank       auth.Grant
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
	f.Roles = auth.DBRoles()
	f.Matrix = groupMatrix(f.Roles)
	f.Conns = s.store.ListConnections()
	f.Blank = auth.Grant{Conn: "*"}
	if len(f.Conns) == 1 {
		f.Blank.Conn = f.Conns[0].ID
	}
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
func groupReadForm(r *http.Request) *groupForm {
	f := &groupForm{
		Name:        strings.TrimSpace(r.PostFormValue("name")),
		Description: strings.TrimSpace(r.PostFormValue("description")),
	}
	conns, dbs, colls, roles := r.PostForm["grant_conn"], r.PostForm["grant_db"], r.PostForm["grant_coll"], r.PostForm["grant_role"]
	at := func(vals []string, i int) string {
		if i < len(vals) {
			return strings.TrimSpace(vals[i])
		}
		return ""
	}
	for i := range max(len(conns), len(dbs), len(colls), len(roles)) {
		g := auth.Grant{Conn: at(conns, i), DB: at(dbs, i), Collection: at(colls, i), Role: auth.DBRole(at(roles, i))}
		// The connection and role selects always submit a value, so a row counts as empty when both text inputs are.
		if g.DB == "" && g.Collection == "" {
			continue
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

func groupIsUserError(err error) bool {
	for _, e := range []error{auth.ErrInvalidName, auth.ErrNameTaken, auth.ErrInvalidGrant, auth.ErrInvalidRole} {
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
	if f.Error = f.validate(s.groupConnNames()); f.Error == "" {
		g, err := s.store.CreateGroup(f.Name, f.Description, f.Grants)
		if err == nil {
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
		ID:          g.ID,
		Name:        g.Name,
		Description: g.Description,
		Grants:      g.Grants,
		Group:       g,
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
	if f.Error = f.validate(s.groupConnNames()); f.Error == "" {
		err := s.store.UpdateGroup(g.ID, f.Name, f.Description, f.Grants)
		if err == nil {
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
	if err := s.store.DeleteGroup(g.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flashRedirect(w, r, "/admin/groups", "success", fmt.Sprintf("Group %s deleted.", g.Name))
}
