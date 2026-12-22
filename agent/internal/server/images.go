package server

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/chatstore"
	"github.com/hasangenc0/bordo/agent/internal/harness"
)

// Limits on pictures attached to a chat message. The app shrinks a photo to well under these before
// it sends it; they exist so a broken or hostile client cannot make the agent hold or forward
// something huge.
const (
	maxImages          = 4
	maxImageBytes      = 5 << 20  // decoded, per picture
	maxTotalImageBytes = 12 << 20 // decoded, per message
	// wsReadLimit is the largest WebSocket frame the agent reads: the total above as base64, plus room
	// for the text. Anything bigger closes the socket instead of being buffered.
	wsReadLimit = 20 << 20
	// keepImagesInHistory is how many of a chat's most recent picture-bearing messages the model still
	// sees as pictures. A picture costs about 1,600 tokens every time the conversation is replayed, so
	// older ones are replaced by a one-line note; the stored message and the app keep showing them.
	keepImagesInHistory = 2
)

// ChatImage is one picture on an incoming chat message.
type ChatImage struct {
	MediaType string `json:"media_type"` // image/png | image/jpeg | image/gif | image/webp
	Data      string `json:"data"`       // base64, standard alphabet
}

// decodeImages checks and decodes the pictures on a message. The errors are written for the person
// using the app and never contain the picture data.
func decodeImages(in []ChatImage) ([]harness.Image, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > maxImages {
		return nil, fmt.Errorf("You can attach up to %d pictures to one message.", maxImages)
	}
	out := make([]harness.Image, 0, len(in))
	total := 0
	for i, im := range in {
		n := i + 1
		// Reject by encoded length first so an oversized string is not decoded at all.
		if base64.StdEncoding.DecodedLen(len(im.Data)) > maxImageBytes+3 {
			return nil, fmt.Errorf("Picture %d is too large (the limit is %d MB).", n, maxImageBytes>>20)
		}
		b, err := base64.StdEncoding.DecodeString(im.Data)
		if err != nil || len(b) == 0 {
			return nil, fmt.Errorf("Picture %d could not be read.", n)
		}
		if len(b) > maxImageBytes {
			return nil, fmt.Errorf("Picture %d is too large (the limit is %d MB).", n, maxImageBytes>>20)
		}
		total += len(b)
		if total > maxTotalImageBytes {
			return nil, fmt.Errorf("The pictures together are too large (the limit is %d MB).", maxTotalImageBytes>>20)
		}
		got := sniffImage(b)
		if got == "" {
			return nil, fmt.Errorf("Picture %d is not a PNG, JPEG, GIF or WebP image.", n)
		}
		if declared := strings.ToLower(strings.TrimSpace(im.MediaType)); declared != got {
			return nil, fmt.Errorf("Picture %d is not the type it says it is.", n)
		}
		out = append(out, harness.Image{MediaType: got, Data: b})
	}
	return out, nil
}

// sniffImage names the image type from its first bytes, or "" when it is none of the allowed ones.
// The declared type is only a claim; the bytes decide.
func sniffImage(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}

// supportsVision reports whether the provider's model can look at pictures.
func supportsVision(p harness.Provider) bool {
	v, ok := p.(harness.VisionProvider)
	return ok && v.Vision()
}

// noVisionMessage is what the user sees when they attach a picture and the model cannot read it. The
// message is not sent, so nothing is lost and they can resend it without the picture.
const noVisionMessage = "The model this server uses can't look at pictures. Switch to a model that can (ANTHROPIC_API_KEY under Connect → Secrets & services, or a DeepSeek Flash model), or send the message without the picture."

// saveImages stores the pictures of a message and returns their references.
func (s *Server) saveImages(chatID string, imgs []harness.Image) ([]chatstore.ImageRef, error) {
	refs := make([]chatstore.ImageRef, 0, len(imgs))
	for _, im := range imgs {
		ref, err := s.chats.SaveImage(chatID, im.MediaType, im.Data)
		if err != nil {
			return nil, errors.New("The picture could not be saved on the server. Try again.")
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// withHistoryImages loads the pictures for the messages the model should still see them in (the
// keepImagesInHistory most recent ones) and gives every older picture-bearing message a short note
// in their place. refs maps an index in msgs to that message's stored pictures.
func (s *Server) withHistoryImages(chatID string, msgs []harness.Message, refs map[int][]chatstore.ImageRef) {
	idx := make([]int, 0, len(refs))
	for i := range msgs {
		if _, ok := refs[i]; ok {
			idx = append(idx, i)
		}
	}
	for k, i := range idx {
		if len(idx)-k > keepImagesInHistory {
			msgs[i].Text = strings.TrimSpace(msgs[i].Text + "\n[The user attached " + plural(len(refs[i]), "picture") + " here earlier; no longer shown.]")
			continue
		}
		for _, ref := range refs[i] {
			b, mt, err := s.chats.LoadImage(chatID, ref.Name)
			if err != nil {
				msgs[i].Text = strings.TrimSpace(msgs[i].Text + "\n[A picture the user attached here is no longer available.]")
				continue
			}
			msgs[i].Images = append(msgs[i].Images, harness.Image{MediaType: mt, Data: b})
		}
	}
}

func plural(n int, word string) string {
	if n == 1 {
		return "a " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// handleChatImage serves a stored picture to the app: GET /chats/{id}/images/{name}. It sits behind
// the same token as the rest of the API. The name is content-derived and never changes, so the
// response can be cached for good.
func (s *Server) handleChatImage(w http.ResponseWriter, r *http.Request) {
	if s.chats == nil {
		http.NotFound(w, r)
		return
	}
	b, mt, err := s.chats.LoadImage(chi.URLParam(r, "id"), chi.URLParam(r, "name"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mt)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	_, _ = w.Write(b)
}
