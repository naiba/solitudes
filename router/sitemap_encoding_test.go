package router

import (
	"encoding/xml"
	"testing"
)

// encodeSitemap writes what xml.MarshalIndent wrote, byte for byte.
func TestSitemapEncodingMatchesXMLMarshal(t *testing.T) {
	marshal := func(urls []sitemapURL) string {
		document := struct {
			XMLName xml.Name     `xml:"http://www.sitemaps.org/schemas/sitemap/0.9 urlset"`
			URLs    []sitemapURL `xml:"url"`
		}{URLs: urls}
		body, err := xml.MarshalIndent(document, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return xml.Header + string(body)
	}
	for _, urls := range [][]sitemapURL{
		nil,
		{{Location: "https://example.test/", ChangeFreq: "daily", Priority: "1.0"}},
		{
			{Location: "https://example.test/", ChangeFreq: "daily", Priority: "1.0"},
			{Location: "https://example.test/a&b<c>'d\"e", LastMod: "2026-12-15", ChangeFreq: "monthly", Priority: "0.8"},
			{Location: "https://example.test/tags/tab\tnew\nline\rreturn/", ChangeFreq: "weekly", Priority: "0.5"},
			{Location: "https://example.test/中文/\uFFFE\x01", LastMod: "2026-01-02", ChangeFreq: "monthly", Priority: "0.8"},
		},
	} {
		if got, want := encodeSitemap(urls), marshal(urls); got != want {
			t.Fatalf("encodeSitemap:\n%s\nxml.MarshalIndent:\n%s", got, want)
		}
	}
}
