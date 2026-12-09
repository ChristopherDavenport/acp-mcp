package acpagent

import (
	"encoding/base64"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
)

const (
	// maxImage is the largest image file sent inline.
	maxImage = 5 << 20
	// maxEmbedded is the largest text file sent as embedded context.
	maxEmbedded = 256 << 10
)

// promptBlocks is the prompt in as content blocks, for the agent p runs,
// whose prompt capabilities decide how each attachment goes.
func (a *Agent) promptBlocks(p *process, in PromptInput) ([]acp.ContentBlock, error) {
	blocks := []acp.ContentBlock{acp.TextBlock(in.Prompt)}
	caps := p.info.AgentCapabilities.PromptCapabilities
	for _, att := range in.Attachments {
		b, err := attachment(att, caps)
		if err != nil {
			return nil, fmt.Errorf("attachment %q: %w", att, err)
		}
		blocks = append(blocks, b)
	}
	return blocks, nil
}

func attachment(att string, caps acp.PromptCapabilities) (acp.ContentBlock, error) {
	if u, err := url.Parse(att); err == nil && u.Scheme != "" && u.Scheme != "file" && len(u.Scheme) > 1 {
		name := filepath.Base(u.Path)
		if name == "." || name == "/" {
			name = u.Host
		}
		return acp.ResourceLinkBlock(name, att), nil
	}
	path := strings.TrimPrefix(att, "file://")
	if !filepath.IsAbs(path) {
		return acp.ContentBlock{}, fmt.Errorf("a file attachment must be an absolute path")
	}
	st, err := os.Stat(path)
	if err != nil {
		return acp.ContentBlock{}, err
	}
	uri := (&url.URL{Scheme: "file", Path: path}).String()
	link := func() (acp.ContentBlock, error) {
		b := acp.ResourceLinkBlock(filepath.Base(path), uri)
		if mt := mimeOf(path, nil); mt != "" {
			b.ResourceLink.MimeType = &mt
		}
		size := st.Size()
		b.ResourceLink.Size = &size
		return b, nil
	}
	if st.IsDir() {
		return link()
	}
	mt := mimeOf(path, nil)
	switch {
	case strings.HasPrefix(mt, "image/") && caps.Image && st.Size() <= maxImage:
		data, err := os.ReadFile(path)
		if err != nil {
			return acp.ContentBlock{}, err
		}
		b := acp.ImageBlock(base64.StdEncoding.EncodeToString(data), mimeOf(path, data))
		b.Image.Uri = &uri
		return b, nil
	case caps.EmbeddedContext && st.Size() <= maxEmbedded:
		data, err := os.ReadFile(path)
		if err != nil {
			return acp.ContentBlock{}, err
		}
		if !utf8.Valid(data) {
			return link()
		}
		tm := mimeOf(path, data)
		return acp.ResourceBlock(acp.EmbeddedResourceResource{TextResourceContents: &acp.TextResourceContents{
			Uri: uri, Text: string(data), MimeType: &tm,
		}}), nil
	}
	return link()
}

// mimeOf is path's media type by extension, else by sniffing data.
func mimeOf(path string, data []byte) string {
	if mt := mime.TypeByExtension(filepath.Ext(path)); mt != "" {
		mt, _, _ = strings.Cut(mt, ";")
		return mt
	}
	if data != nil {
		mt, _, _ := strings.Cut(http.DetectContentType(data), ";")
		return mt
	}
	return ""
}
