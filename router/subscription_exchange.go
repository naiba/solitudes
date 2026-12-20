package router

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

type subscriptionOutline struct {
	Name   string `xml:"text,attr"`
	Type   string `xml:"type,attr,omitempty"`
	XMLURL string `xml:"xmlUrl,attr,omitempty"`
	Actor  string `xml:"actor,attr,omitempty"`
	Group  string `xml:"group,attr,omitempty"`
}
type subscriptionOPML struct {
	XMLName xml.Name              `xml:"opml"`
	Version string                `xml:"version,attr"`
	Items   []subscriptionOutline `xml:"body>outline"`
}

func exportSources(w http.ResponseWriter, r *http.Request) error {
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	var sources []struct {
		model.FollowedSource
		GroupName string
	}
	if err := solitudes.System.DB.Table("followed_sources AS f").Select("f.*,g.name AS group_name").Joins("LEFT JOIN source_groups g ON f.group_id=g.id AND f.account_id=g.account_id").Where("f.account_id=?", a.ID).Order("g.position,f.name,f.id").Scan(&sources).Error; err != nil {
		return err
	}
	format := queryValue(r, "format")
	var b bytes.Buffer
	switch format {
	case "opml":
		doc := subscriptionOPML{Version: "2.0"}
		for _, s := range sources {
			item := subscriptionOutline{Name: firstNonEmpty(s.Name, s.Handle, s.Target), Group: s.GroupName}
			if s.Kind == model.FollowKindFeed {
				item.Type = "rss"
				item.XMLURL = s.Target
			} else {
				item.Type = "activitypub"
				item.Actor = s.Target
			}
			doc.Items = append(doc.Items, item)
		}
		b.WriteString(xml.Header)
		if err := xml.NewEncoder(&b).Encode(doc); err != nil {
			return err
		}
		w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	case "csv":
		out := csv.NewWriter(&b)
		out.Write([]string{"target", "group", "kind"})
		for _, s := range sources {
			// Spreadsheet programs evaluate formula-like cells even in quoted CSV.
			group := s.GroupName
			if strings.ContainsAny(firstRune(strings.TrimSpace(group)), "=+-@'") {
				group = "'" + group
			}
			out.Write([]string{s.Target, group, s.Kind})
		}
		out.Flush()
		if err := out.Error(); err != nil {
			return err
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	default:
		return newHTTPError(400)
	}
	w.Header().Set("Content-Disposition", `attachment; filename="subscriptions.`+format+`"`)
	w.Header().Set("Cache-Control", "private, no-store")
	_, err = w.Write(b.Bytes())
	return err
}
func firstRune(value string) string {
	for _, r := range value {
		return string(r)
	}
	return ""
}

type importedSubscription struct{ target, group string }

func parseSubscriptions(raw string) ([]importedSubscription, error) {
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
	var rows []importedSubscription
	invalid := errors.New("invalid subscription file")
	if raw == "" || len(raw) > 1<<20 {
		return nil, invalid
	}
	if strings.HasPrefix(raw, "<") {
		d := xml.NewDecoder(strings.NewReader(raw))
		var groups []string
		depth := 0
		for {
			token, err := d.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, invalid
			}
			switch x := token.(type) {
			case xml.StartElement:
				depth++
				if depth > 32 || depth == 1 && x.Name.Local != "opml" {
					return nil, invalid
				}
				if x.Name.Local != "outline" {
					continue
				}
				var item subscriptionOutline
				for _, attr := range x.Attr {
					switch strings.ToLower(attr.Name.Local) {
					case "xmlurl":
						item.XMLURL = attr.Value
					case "actor":
						item.Actor = attr.Value
					case "group":
						item.Group = attr.Value
					case "text":
						item.Name = attr.Value
					}
				}
				group := item.Group
				if group == "" && len(groups) > 0 {
					group = groups[len(groups)-1]
				}
				if target := firstNonEmpty(item.XMLURL, item.Actor); target != "" {
					rows = append(rows, importedSubscription{target, group})
				}
				groups = append(groups, item.Name)
			case xml.EndElement:
				depth--
				if x.Name.Local == "outline" {
					groups = groups[:len(groups)-1]
				}
			}
			if len(rows) > model.MaxFollowsPerAccount {
				return nil, invalid
			}
		}
	} else {
		reader := csv.NewReader(strings.NewReader(raw))
		reader.FieldsPerRecord = -1
		own := false
		for i := 0; ; i++ {
			row, err := reader.Read()
			if err == io.EOF {
				break
			}
			if err != nil || len(row) == 0 {
				return nil, invalid
			}
			target := strings.TrimSpace(row[0])
			if i == 0 {
				own = target == "target"
				if own || strings.EqualFold(target, "Account address") {
					continue
				}
			}
			if !strings.Contains(target, "://") && strings.Contains(target, "@") && !strings.HasPrefix(target, "@") {
				target = "@" + target
			}
			group := ""
			if own && len(row) > 1 {
				group = strings.TrimPrefix(row[1], "'")
			}
			rows = append(rows, importedSubscription{target, group})
			if len(rows) > model.MaxFollowsPerAccount {
				return nil, invalid
			}
		}
	}
	if len(rows) == 0 {
		return nil, invalid
	}
	for _, row := range rows {
		if row.target == "" || !validLibraryText(row.target, 2048) || !validLibraryText(row.group, 60) {
			return nil, invalid
		}
	}
	return rows, nil
}

// Every import performs the same controlled resolution, quota checks and
// atomic enqueue as an individual follow. Report partial success explicitly.
func importSources(w http.ResponseWriter, r *http.Request) error {
	a, err := requireFederatedMember(w, r)
	if err != nil {
		return err
	}
	raw := formValue(r, "subscriptions")
	if file, _, e := r.FormFile("file"); e == nil {
		defer file.Close()
		b, e := io.ReadAll(io.LimitReader(file, (1<<20)+1))
		if e != nil {
			return newHTTPError(400)
		}
		raw = string(b)
	}
	rows, err := parseSubscriptions(raw)
	if err != nil {
		return newHTTPError(400)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	var failed []string
	for _, row := range rows {
		if ctx.Err() != nil {
			failed = append(failed, row.target)
			continue
		}
		_, err := followSource(ctx, a, row.target, sourceDestination{importName: strings.TrimSpace(row.group)})
		if err != nil {
			failed = append(failed, row.target)
		}
	}
	return followingRender(w, r, "admin/import_results", followingTr(r).T("import_subscriptions"), viewData{"tab": "sources", "federated": true, "imported": len(rows) - len(failed), "failed": failed})
}
