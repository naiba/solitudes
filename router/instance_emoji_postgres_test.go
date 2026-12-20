//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

func initializeTestEmojis(t *testing.T) {
	t.Helper()
	sys := solitudes.System
	if err := sys.DB.AutoMigrate(&model.InstanceEmoji{}); err != nil {
		t.Fatal(err)
	}
	if err := sys.Emojis.Initialize(sys.DB); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresInstanceEmojiPublication(t *testing.T) {
	s, app := discoveryApplication(t)
	initializeTestEmojis(t)
	get := func(path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", publicBaseURL()+path, nil)
		if token != "" {
			r.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w
	}
	var entries []publicEmoji
	list := get("/api/v1/custom_emojis", "")
	if list.Code != 200 || json.Unmarshal(list.Body.Bytes(), &entries) != nil || len(entries) != 48 {
		t.Errorf("public starter emoji list: %d, %d entries", list.Code, len(entries))
	}
	counts := map[string]int{}
	for _, entry := range entries {
		if !emojiCode.MatchString(entry.Shortcode) || !entry.Visible || entry.StaticURL != entry.URL || !strings.HasPrefix(entry.URL, publicBaseURL()+"/api/emoji/") {
			t.Fatalf("invalid built-in metadata: %+v", entry)
		}
		image := get(strings.TrimPrefix(entry.URL, publicBaseURL()), "")
		if image.Code != 200 || prepareEmoji(&model.InstanceEmoji{}, image.Body.Bytes()) != nil {
			t.Fatalf("unusable built-in image: %s", entry.Shortcode)
		}
		counts[entry.Category]++
	}
	if counts["Blobfox"] != 24 || counts["Blobhaj"] != 24 {
		t.Errorf("expected both starter packs, got %v", counts)
	}
	if page := get("/admin/emojis", "author-session"); page.Code != 200 || !strings.Contains(page.Body.String(), "Blobhaj") || strings.Contains(page.Body.String(), `class="wf-card emoji-entry"`) {
		t.Errorf("admin library: %d", page.Code)
	}
	for pack, credit := range map[string]string{"blobfox": "Volpeon", "blobhaj": "Heatherhorns"} {
		notice := get("/static/site/shared/"+pack+"-license.txt", "")
		if notice.Code != 200 || !strings.HasPrefix(notice.Header().Get("Content-Type"), "text/plain") || !strings.Contains(notice.Body.String(), credit) {
			t.Errorf("missing public attribution for %s: %d", pack, notice.Code)
		}
	}
	for _, tags := range []string{"go", "Topic,go"} {
		post := s.post
		post.RawTags = tags
		post.ParseTags()
		post.Content = ":blobhaj_heart: :blobhaj_heart: :blobfoxwave: `:blobhaj_mlem:`\n\n" + "```access:members\n:blobhaj_peek:\n```"
		obj := articleObject(&post)
		encoded, _ := json.Marshal(obj["tag"])
		if strings.Count(string(encoded), `"type":"Emoji"`) != 2 || !strings.Contains(string(encoded), "#go") || strings.Contains(string(encoded), "blobhaj_peek") || strings.Contains(string(encoded), "blobhaj_mlem") || obj["image"] != nil || obj["attachment"] != nil {
			t.Errorf("wrong %s tags or cover: %s", tags, encoded)
		}
	}
	form := url.Values{"action": {"publish_status"}, "audience": {"followers"}, "body": {":cat:"}, "emoji": {"cat"}, "icon": {"/upload/cat.png"}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 400 {
		t.Errorf("writer supplied arbitrary artwork: %d", code)
	}
}

func TestPostgresInstanceEmojiManagement(t *testing.T) {
	s, app := discoveryApplication(t)
	initializeTestEmojis(t)
	const admin = "author-session"
	const editor = "reader-session"
	const path = "/admin/emojis"
	picture := pngBytes(t)
	call := func(method, path, session string, form url.Values, image []byte, origin string) *httptest.ResponseRecorder {
		var data bytes.Buffer
		var contentType string
		if image != nil {
			m := multipart.NewWriter(&data)
			for key := range form {
				if err := m.WriteField(key, form.Get(key)); err != nil {
					panic(err)
				}
			}
			part, err := m.CreateFormFile("image", "cat.png")
			if err != nil {
				panic(err)
			}
			if _, err = part.Write(image); err != nil {
				panic(err)
			}
			if err = m.Close(); err != nil {
				panic(err)
			}
			contentType = m.FormDataContentType()
		} else if form != nil {
			data.WriteString(form.Encode())
			contentType = "application/x-www-form-urlencoded"
		}
		r := httptest.NewRequest(method, publicBaseURL()+path, &data)
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", contentType)
		if session != "" {
			r.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: session})
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w
	}
	get := func(target, session string) *httptest.ResponseRecorder {
		return call("GET", target, session, nil, nil, publicBaseURL())
	}
	post := func(form url.Values, img []byte, want int) {
		t.Helper()
		w := call("POST", path, admin, form, img, publicBaseURL())
		if w.Code != want || want == 303 && w.Header().Get("Location") != path {
			t.Fatalf("%v got %d, want %d, body %.200s", form, w.Code, want, w.Body.String())
		}
	}
	fox, ok := solitudes.System.Emojis.Lookup()("blobfox")
	if !ok {
		t.Fatal("missing built-in")
	}
	if w := call("POST", path, admin, url.Values{"action": {"delete"}, "id": {fox.ID}}, nil, publicBaseURL()); w.Code != 403 || get(emojiPath(fox.ID), "").Code != 200 {
		t.Fatalf("built-in deletion must be refused without removing artwork, got %d", w.Code)
	}
	groupRequest := func(action, id, name string) url.Values {
		return url.Values{"action": {action}, "id": {id}, "name": {name}}
	}
	for _, name := range []string{"", "  ", "a\nb", strings.Repeat("界", 49)} {
		post(groupRequest("group_create", "", name), nil, 400)
	}
	for _, name := range []string{"Cats", "Pet"} {
		post(groupRequest("group_create", "", name), nil, 303)
	}
	post(groupRequest("group_create", "", " Cats "), nil, 409)
	category := func(name string) string {
		t.Helper()
		var row model.EmojiCategory
		if err := s.db.Take(&row, "name=?", name).Error; err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	cats, pet := category("Cats"), category("Pet")
	create := url.Values{"action": {"create"}, "code": {"cat"}, "category": {cats}}
	if get(path, editor).Code != 403 || call("POST", path, editor, create, picture, publicBaseURL()).Code != 403 || call("POST", path, admin, create, picture, "https://foreign.example").Code != 403 {
		t.Fatal("editor or cross-origin request reached emoji management")
	}
	for _, bad := range []string{"", ":no:", "🙃", strings.Repeat("a", 33)} {
		post(url.Values{"action": {"create"}, "code": {bad}}, picture, 400)
	}
	post(create, []byte("<svg></svg>"), 400)
	post(create, bytes.Repeat([]byte{0}, maxEmojiBytes+1), 400)
	post(create, nil, 400)
	post(url.Values{"action": {"create"}, "code": {"cat"}, "category": {strings.Repeat("界", 49)}}, picture, 400)
	post(url.Values{"action": {"create"}, "code": {"cat"}, "source": {"https://foreign.example/"}}, picture, 400)
	var group sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		group.Go(func() { codes <- call("POST", path, admin, create, picture, publicBaseURL()).Code })
	}
	group.Wait()
	first, second := <-codes, <-codes
	if !(first == 303 && second == 409 || first == 409 && second == 303) {
		t.Fatalf("duplicate race: %d, %d", first, second)
	}
	lookup := func(code string) model.InstanceEmoji {
		t.Helper()
		e, ok := solitudes.System.Emojis.Lookup()(code)
		if !ok {
			t.Fatalf("missing %s", code)
		}
		return e
	}
	active := lookup("cat")
	assertCategories := func(want ...string) {
		t.Helper()
		page := get(path, admin)
		doc, err := goquery.NewDocumentFromReader(page.Body)
		if page.Code != http.StatusOK || err != nil {
			t.Fatalf("emoji management page: %d, %v", page.Code, err)
		}
		names := doc.Find(".emoji-folder[data-name]").Map(func(_ int, folder *goquery.Selection) string { return folder.AttrOr("data-name", "") })
		if !slices.Equal(names, want) || doc.Find(".emoji-entry,.emoji-create").Length() != 0 {
			t.Errorf("category index %q, want %q without item editors", names, want)
		}
	}
	assertCategories("Blobfox", "Blobhaj", "Cats", "Pet")
	if page := get(path+"?category="+cats, admin); page.Code != 200 || !strings.Contains(page.Body.String(), `data-code="cat"`) || strings.Contains(page.Body.String(), `data-code="blobfox"`) {
		t.Error("category must contain only its members")
	}
	for _, ids := range [][]string{nil, {active.ID, active.ID}, {active.ID, "invalid"}} {
		post(url.Values{"action": {"disable"}, "id": ids}, nil, 400)
	}
	post(url.Values{"action": {"delete"}, "id": {active.ID, fox.ID}}, nil, 403)
	if lookup("cat").ID != active.ID || lookup("blobfox").ID != fox.ID {
		t.Fatal("mixed delete was not atomic")
	}

	// A custom name can also be a built-in Markdown alias. It must reach
	// the picker, rendered article and outgoing tags under the same name.
	article := s.post
	article.Content = ":cat: :smile:"
	if rendered := string(localEmojiHTML(articleMarkdown(article.ID, article.Content))); !strings.Contains(rendered, emojiPath(active.ID)) || strings.Contains(rendered, ":smile:") {
		t.Errorf("shortcode collision: %s", rendered)
	}
	if body := articleObject(&article)["content"].(string); !strings.Contains(body, ":cat:") {
		t.Errorf("alias lost from AP: %s", body)
	}
	if active.Category != "Cats" || active.Image != nil {
		t.Fatalf("wrong catalog metadata: %+v", active)
	}
	imagePath := emojiPath(active.ID)
	w := get(imagePath, "")
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), picture) || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("wrong public image %d, %v", w.Code, w.Header())
	}
	edit := func(id, action string) url.Values {
		return url.Values{"id": {id}, "action": {action}, "category": {pet}}
	}
	post(edit(active.ID, "category"), nil, 303)
	if lookup("cat").Category != "Pet" {
		t.Fatal("category not refreshed")
	}
	post(edit(active.ID, "disable"), nil, 303)
	assertCategories("Blobfox", "Blobhaj", "Cats", "Pet")
	post(create, picture, 409)
	original := lookup("blobfox")
	assertCommentEditor := func(picker bool) {
		t.Helper()
		page := get("/"+s.post.Slug, editor)
		doc, err := goquery.NewDocumentFromReader(page.Body)
		if page.Code != http.StatusOK || err != nil {
			t.Fatalf("comment page: %d, %v", page.Code, err)
		}
		form := doc.Find("#reply")
		if got := form.Find(".comment-editor .comment-toolbar .emoji-trigger").Length(); got > 1 || (got == 1) != picker {
			t.Errorf("got %d emoji buttons, want picker %v", got, picker)
		}
		if form.Find(".comment-format-help, #comment-format-hint, [data-emoji-example]").Length() != 0 ||
			form.Find(`.comment-editor > textarea[placeholder="Write a comment (Markdown supported)"]`).Length() != 1 ||
			form.Find(`button[data-format="bold"]`).Length() != 1 || form.Find(".comment-preview-toggle").Length() != 1 ||
			form.Find(".comment-editor ~ #comment-preview[hidden]").Length() != 1 {
			t.Error("changing the emoji catalog should leave the Markdown editor and preview intact")
		}
	}
	assertCommentEditor(true)
	post(edit(original.ID, "delete"), nil, 403)
	post(edit(original.ID, "disable"), nil, 303)
	if err := solitudes.System.Emojis.Initialize(s.db); err != nil {
		t.Fatal(err)
	}
	if get(imagePath, "").Code != 404 || get(path+"/"+active.ID, editor).Code != 403 || get(path+"/"+active.ID, admin).Code != 200 || get(emojiPath(original.ID), "").Code != 404 {
		t.Fatal("disabled or deleted image access after restart")
	}
	assertCommentEditor(true)
	if got := string(localEmojiText(":cat: :blobfox:")); got != ":cat: :blobfox:" {
		t.Fatalf("hidden emoji %s", got)
	}
	assertLiteralAlias := func() {
		t.Helper()
		if got := string(localEmojiHTML(articleMarkdown(article.ID, article.Content))); !strings.Contains(got, ":cat:") || strings.Contains(got, "/api/emoji/") {
			t.Errorf("unavailable custom alias should remain literal: %s", got)
		}
		if got := emojiTags(articleObject(&article)); got != "" {
			t.Errorf("unavailable emoji still advertised: %s", got)
		}
	}
	assertLiteralAlias()
	list := get("/api/v1/custom_emojis", "").Body.String()
	if strings.Contains(list, active.ID) || strings.Contains(list, original.ID) {
		t.Fatal("unpublished image in catalog")
	}
	post(edit(active.ID, "enable"), nil, 303)
	if lookup("cat").ID != active.ID {
		t.Fatal("enable replaced image")
	}
	post(edit(active.ID, "delete"), nil, 303)
	assertCategories("Blobfox", "Blobhaj", "Cats", "Pet")
	assertLiteralAlias()
	post(create, picture, 303)
	post(edit(active.ID, "disable"), nil, 404)
	if get(imagePath, "").Code != 404 || lookup("cat").ID == active.ID {
		t.Fatal("old URL or stale form reused")
	}
	replacementID := lookup("cat").ID
	var auditCount int64
	if err := s.db.Model(&model.AuditEvent{}).Where("action LIKE 'emoji.%' AND outcome='success'").Count(&auditCount).Error; err != nil || auditCount != 9 {
		t.Fatalf("audit: %d %v", auditCount, err)
	}
	rollback := errors.New("rollback catalog")
	if err := solitudes.System.Emojis.Update(s.db, func(tx *gorm.DB) error {
		if err := tx.Model(&model.InstanceEmoji{}).Where("code=?", "cat").Update("disabled", true).Error; err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) || get(emojiPath(lookup("cat").ID), "").Code != 200 {
		t.Fatal("failed update changed catalog")
	}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/custom_emojis":
			w.Write([]byte(`[{"shortcode":"other","url":"http://127.0.0.1/hidden.png"},{"shortcode":"wave","url":"http://art.example/wave.png"}]`))
		case "/wave.png":
			w.Write(picture)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	proxy := egresstest.UseRouted(t, map[string][]string{"art.example": {"93.184.215.14"}}, nil, map[string]string{"93.184.215.14:80": remote.Listener.Addr().String()})
	for _, tc := range []struct {
		code, source string
		want         int
	}{
		{"wave", "http://art.example", 303}, {"other", "http://art.example", 400}, {"none", "http://art.example", 400}, {"copy", "http://art.example/wave.png", 303}, {"internal", "http://127.0.0.1/hidden.png", 400},
	} {
		post(url.Values{"action": {"create"}, "code": {tc.code}, "source": {tc.source}}, nil, tc.want)
	}
	if len(proxy.Targets()) != 5 || !bytes.Equal(get(emojiPath(lookup("wave").ID), "").Body.Bytes(), picture) || lookup("copy").ID == lookup("wave").ID {
		t.Fatalf("proxy or local copy failure: %v", proxy.Targets())
	}
	var animated bytes.Buffer
	frame := func(c color.Color) *image.Paletted {
		return image.NewPaletted(image.Rect(0, 0, 3, 2), color.Palette{c})
	}
	if err := gif.EncodeAll(&animated, &gif.GIF{
		Image: []*image.Paletted{frame(color.White), frame(color.Black)},
		Delay: []int{10, 10},
	}); err != nil {
		t.Fatal(err)
	}
	const longest = "abcdefgh_1234567890_abcdefghijkl"
	post(url.Values{"action": {"create"}, "code": {longest}}, animated.Bytes(), 303)
	var catalog []publicEmoji
	if err := json.Unmarshal(get("/api/v1/custom_emojis", "").Body.Bytes(), &catalog); err != nil {
		t.Fatal(err)
	}
	target := emojiPath(lookup(longest).ID)
	originalGIF := get(target, "")
	found := false
	for _, entry := range catalog {
		if entry.Shortcode != longest {
			continue
		}
		found = true
		if entry.URL != publicBaseURL()+target || entry.StaticURL != entry.URL+"?static=1" || originalGIF.Code != 200 || originalGIF.Header().Get("Content-Type") != "image/gif" || !bytes.Equal(originalGIF.Body.Bytes(), animated.Bytes()) {
			t.Fatalf("invalid GIF listing or content: %+v", entry)
		}
		still := get(strings.TrimPrefix(entry.StaticURL, publicBaseURL()), "")
		img, err := png.Decode(still.Body)
		if err != nil || still.Code != 200 || still.Header().Get("Content-Type") != "image/png" || color.GrayModel.Convert(img.At(0, 0)) != (color.Gray{Y: 255}) {
			t.Fatalf("expected first frame as PNG, got %d %v", still.Code, err)
		}
	}
	if !found {
		t.Fatal("GIF missing from public catalog")
	}
	if err := solitudes.System.Emojis.Update(s.db, func(tx *gorm.DB) error {
		return tx.Model(&model.InstanceEmoji{}).Where("NOT disabled").Update("disabled", true).Error
	}); err != nil {
		t.Fatal(err)
	}
	if body := get("/api/v1/custom_emojis", "").Body.String(); strings.TrimSpace(body) != "[]" {
		t.Fatalf("empty catalog %s", body)
	}
	assertCommentEditor(false)
	// Uncategorized uploads and disabled packs must not create duplicate or blank options.
	assertCategories("Blobfox", "Blobhaj", "Cats", "Pet")
	post(groupRequest("group_up", category("Blobfox"), ""), nil, 400)
	post(groupRequest("group_down", pet, ""), nil, 400)
	post(groupRequest("group_rename", cats, "Pet"), nil, 409)
	post(groupRequest("group_rename", cats, strings.Repeat("界", 48)), nil, 303)
	post(groupRequest("group_up", cats, ""), nil, 303)
	post(groupRequest("group_rename", category("Blobfox"), "Foxes"), nil, 303)
	post(groupRequest("group_delete", category("Foxes"), ""), nil, 303)
	post(edit(original.ID, "delete"), nil, 403)
	post(url.Values{"action": {"enable"}, "id": {original.ID, replacementID}}, nil, 303)
	if err := solitudes.System.Emojis.Initialize(s.db); err != nil {
		t.Fatal(err)
	}
	assertCategories(strings.Repeat("界", 48), "Blobhaj", "Pet")
	if got := lookup("blobfox"); got.ID != original.ID || got.Category != "" || !got.BuiltIn {
		t.Fatalf("built-in lost after deleting category: %+v", got)
	}
	if err := json.Unmarshal(get("/api/v1/custom_emojis", "").Body.Bytes(), &catalog); err != nil || len(catalog) != 2 || catalog[0].Shortcode != "cat" || catalog[1].Shortcode != "blobfox" {
		t.Fatalf("picker order and membership after restart: %v %v", catalog, err)
	}
	post(url.Values{"action": {"category"}, "category": {pet}, "id": {original.ID, lookup("cat").ID}}, nil, 303)
	if lookup("cat").Category != "Pet" || lookup("blobfox").Category != "Pet" {
		t.Fatal("batch move failed")
	}
	post(groupRequest("group_delete", pet, ""), nil, 303)
	post(url.Values{"action": {"category"}, "category": {pet}, "id": {original.ID}}, nil, 404)
}

func TestPostgresInstanceEmojiOwnership(t *testing.T) {
	s, app := discoveryApplication(t)
	initializeTestEmojis(t)
	body := `<a href="/:blobfox:">:blobfox:</a><pre>:blobfox:</pre><code>:blobfox:</code><span title=":blobfox:">:blobfox: https://a.example/:blobfox: :unknown:</span>`
	rendered := string(localEmojiHTML(body))
	if strings.Count(rendered, "custom-emoji") != 1 || !strings.Contains(rendered, `title=":blobfox:"`) || !strings.Contains(rendered, "https://a.example/:blobfox: :unknown:") {
		t.Fatalf("unsafe rendering: %s", rendered)
	}
	if got := string(localEmojiText("<script>" + strings.Repeat(":blobfox:", 101))); strings.Count(got, "custom-emoji") != 100 || strings.Contains(got, "<script>") {
		t.Fatalf("incorrect expansion or escaping: %.180s", got)
	}
	for _, tags := range []string{"", `{":blobfox:":"https://a.example/p.png"}`} {
		got := string(displayedComment(":blobfox:", false, "activitypub", tags))
		if strings.Contains(got, "/api/emoji/") || strings.Contains(got, "/r/img?") != (tags != "") {
			t.Fatalf("cross-instance replacement: %s", got)
		}
	}
	r := httptest.NewRequest("POST", publicBaseURL()+"/api/comment/preview", strings.NewReader("{\"content\":\"Hi :blobfox: `:blobhaj_mlem:`\"}"))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", publicBaseURL())
	r.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	var preview struct{ HTML string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &preview) != nil || strings.Count(preview.HTML, "custom-emoji") != 1 || !strings.Contains(preview.HTML, "<code>:blobhaj_mlem:</code>") {
		t.Fatalf("preview %d %s", w.Code, w.Body.String())
	}
	remote := model.RemotePost{ID: s.post.ID, Kind: model.FollowKindFediverse, ObjectID: "https://social.example/1", AuthorID: "https://social.example/users/lin", AuthorHandle: "@lin@social.example"}
	comment := model.Comment{ID: s.post.ID, Account: &s.author, AccountID: &s.author.ID, Content: "Hi :blobfox: `:blobhaj_mlem:`", Markdown: true}
	for _, kind := range []string{"article", "conversation", "direct"} {
		article := &s.post
		if kind == "conversation" {
			comment.RemotePostID, comment.RemotePost = &remote.ID, &remote
			article = nil
		}
		if kind == "direct" {
			comment.RemotePostID, comment.RemotePost = nil, nil
			comment.DirectTo, comment.Private = remote.AuthorID, true
			article = nil
		}
		obj, err := commentObject(&comment, article)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(withContext(obj))
		if strings.Count(string(encoded), `"type":"Emoji"`) != 1 || !bytes.Contains(encoded, []byte(`"name":":blobfox:"`)) || !bytes.Contains(encoded, []byte("joinmastodon.org/ns#Emoji")) || kind == "conversation" && !bytes.Contains(encoded, []byte(`"type":"Mention"`)) || kind == "direct" && bytes.Contains(encoded, []byte("activitystreams#Public")) {
			t.Fatalf("%s reply: %s", kind, encoded)
		}
	}
	var codes strings.Builder
	for _, e := range solitudes.System.Emojis.Entries() {
		codes.WriteString(":" + e.Code + ": ")
	}
	obj := map[string]any{"content": codes.String()}
	addEmojiTags(obj)
	if tags, _ := obj["tag"].([]any); len(tags) != 32 {
		t.Fatalf("expected 32 unique tags, got %d", len(tags))
	}
}
