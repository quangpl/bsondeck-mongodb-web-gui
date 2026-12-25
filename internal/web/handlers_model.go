package web

import (
	"net/http"
	"slices"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/explorer"
)

type dataModelData struct {
	Model                *explorer.DataModel
	Mermaid, DatabaseURL string
}

// handleDataModel draws the collections the user may read and how they reference each other.
func (s *Server) handleDataModel(w http.ResponseWriter, r *http.Request) {
	u, c, db := s.user(r), s.conn(r), r.PathValue("db")
	colls, err := s.exp(r).CollectionNames(r.Context(), db)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	colls = slices.DeleteFunc(colls, func(cr explorer.CollRef) bool { return !u.Can(auth.ActFind, c.ID, db, cr.Name) })
	// An empty database is an empty diagram for someone who may read all of it.
	if len(colls) == 0 && !s.can(w, r, auth.ActFind, db, "") {
		return
	}
	m, err := s.exp(r).DataModel(r.Context(), db, colls)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "datamodel", View{
		Title:  "Data model",
		Crumbs: []Crumb{{Label: "Connections", URL: "/"}, {Label: c.Name, URL: connURL(c.ID)}, {Label: db, URL: dbURL(c.ID, db)}, {Label: "Data model"}},
		Data:   dataModelData{Model: m, Mermaid: explorer.Mermaid(m), DatabaseURL: dbURL(c.ID, db)},
	})
}
