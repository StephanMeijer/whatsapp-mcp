// SPDX-License-Identifier: MPL-2.0

package wa

import (
	"context"
	"crypto/aes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"github.com/StephanMeijer/whatsapp-mcp/internal/store"
)

// MaxMediaBytes is the largest file Media downloads.
const MaxMediaBytes = 16 << 20

// mediaEncOverhead is the most bytes an encrypted upload adds to its
// plaintext: AES-CBC padding plus whatsmeow's 10-byte MAC.
const mediaEncOverhead = aes.BlockSize + 10

// mediaTimeout bounds one transfer with WhatsApp's media servers, which
// whatsmeow's HTTP client leaves unbounded. A variable so tests can shorten it.
var mediaTimeout = 2 * time.Minute

var errMediaTimeout = errors.New("WhatsApp's media server did not answer in time")

var errTooLarge = fmt.Errorf("file is over the %d MB limit", MaxMediaBytes>>20)

// cappedFile refuses a write past the limit, so a sender lying about
// FileLength cannot make a download fill memory or disk.
type cappedFile struct {
	whatsmeow.File
}

func (f *cappedFile) Write(p []byte) (int, error) {
	pos, err := f.File.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	if pos+int64(len(p)) > MaxMediaBytes+mediaEncOverhead {
		return 0, errTooLarge
	}
	return f.File.Write(p)
}

// ErrNoMediaRef means a media message was archived without what is needed
// to download it, before downloads were supported.
var ErrNoMediaRef = errors.New("this media was archived before downloads were supported, so it cannot " +
	"be downloaded unless WhatsApp sends the message again (for example in a later history sync)")

// Media is a downloaded, decrypted media file.
type Media struct {
	Kind     store.MediaKind // never poll
	MIMEType string
	FileName string // documents only
	Data     []byte
}

// downloadable is what every archived media sub-message provides.
type downloadable interface {
	whatsmeow.DownloadableMessage
	GetMimetype() string
	GetFileLength() uint64
}

// Media downloads and decrypts an archived media message's file.
func (c *Client) Media(ctx context.Context, m store.Message) (Media, error) {
	if m.MediaType == "" {
		return Media{}, errors.New("this message has no media")
	}
	switch m.MediaType {
	case store.MediaPoll:
		return Media{}, errors.New("this message is a poll, which has no file; its question and options are the message text")
	case store.MediaLocation:
		return Media{}, errors.New("this message is a location, which has no file; its place and coordinates are the message text")
	case store.MediaContact:
		return Media{}, errors.New("this message is a contact card, which has no file; its names and numbers are the message text")
	}
	if len(m.MediaRef) == 0 {
		return Media{}, ErrNoMediaRef
	}
	sub, fileName, err := decodeMediaRef(m.MediaType, m.MediaRef)
	if err != nil {
		return Media{}, err
	}
	if size := sub.GetFileLength(); size > MaxMediaBytes {
		return Media{}, fmt.Errorf("file is %d MB, over the %d MB limit", size>>20, MaxMediaBytes>>20)
	}
	f, err := os.CreateTemp("", "wa-media-*")
	if err != nil {
		return Media{}, fmt.Errorf("download media: %w", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	err = c.cli.DownloadToFile(ctx, sub, &cappedFile{File: f})
	if errors.Is(err, context.DeadlineExceeded) {
		return Media{}, errMediaTimeout
	}
	if mediaGone(err) {
		return Media{}, errors.New("this media is no longer on WhatsApp's servers (they keep files for a limited time)")
	}
	if errors.Is(err, errTooLarge) {
		return Media{}, errTooLarge
	}
	if err != nil {
		return Media{}, fmt.Errorf("download media: %w", err)
	}
	// FileLength above is the sender's claim; this is the file's own size.
	info, err := f.Stat()
	if err != nil {
		return Media{}, fmt.Errorf("download media: %w", err)
	}
	if info.Size() > MaxMediaBytes {
		return Media{}, errTooLarge
	}
	data, err := os.ReadFile(f.Name())
	if err != nil {
		return Media{}, fmt.Errorf("download media: %w", err)
	}
	return Media{Kind: m.MediaType, MIMEType: sub.GetMimetype(), FileName: fileName, Data: data}, nil
}

// upload sends a file to WhatsApp's media servers, within mediaTimeout.
func (c *Client) upload(ctx context.Context, data []byte, kind store.MediaKind) (whatsmeow.UploadResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	up, err := c.cli.Upload(ctx, data, mediaTypeFor(kind))
	if errors.Is(err, context.DeadlineExceeded) {
		return up, errMediaTimeout
	}
	if err != nil {
		return up, fmt.Errorf("upload: %w", err)
	}
	return up, nil
}

// mediaGone reports whether a download failed because WhatsApp no longer
// serves the file; whatsmeow ends its retries on these statuses too.
func mediaGone(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

// mediaRef marshals a message's media sub-message, which holds what is
// needed to download it later; nil for messages without media. The cases
// mirror messageContent, so the ref matches the archived MediaType. An
// extended text message (a reply or a link preview) is kept whole only for
// the account's own messages (fromMe), so that an edit can rebuild it with
// its quote; for others it would only hold text and quotes that nothing
// reads and that an edit would leave behind. A poll's ref is the poll itself,
// for anyone's poll, as votes name options only by a hash of their text.
// Plain text has no ref.
func mediaRef(m *waE2E.Message, fromMe bool) []byte {
	var sub proto.Message
	switch {
	case m.GetConversation() != "":
		return nil
	case m.GetExtendedTextMessage() != nil:
		if !fromMe {
			return nil
		}
		sub = m.GetExtendedTextMessage()
	case m.GetImageMessage() != nil:
		sub = m.GetImageMessage()
	case m.GetVideoMessage() != nil:
		sub = m.GetVideoMessage()
	case m.GetAudioMessage() != nil:
		sub = m.GetAudioMessage()
	case m.GetDocumentMessage() != nil:
		sub = m.GetDocumentMessage()
	case m.GetStickerMessage() != nil:
		sub = m.GetStickerMessage()
	case pollCreation(m) != nil:
		sub = pollCreation(m)
	default:
		return nil
	}
	ref, err := proto.Marshal(sub)
	if err != nil {
		return nil
	}
	return ref
}

// decodeMediaRef restores the media sub-message saved by mediaRef.
func decodeMediaRef(kind store.MediaKind, ref []byte) (downloadable, string, error) {
	var sub interface {
		downloadable
		proto.Message
	}
	switch kind {
	case store.MediaImage:
		sub = &waE2E.ImageMessage{}
	case store.MediaVideo:
		sub = &waE2E.VideoMessage{}
	case store.MediaAudio:
		sub = &waE2E.AudioMessage{}
	case store.MediaDocument:
		sub = &waE2E.DocumentMessage{}
	case store.MediaSticker:
		sub = &waE2E.StickerMessage{}
	default:
		return nil, "", fmt.Errorf("unknown media type %q", kind)
	}
	if err := proto.Unmarshal(ref, sub); err != nil {
		return nil, "", fmt.Errorf("decode media reference: %w", err)
	}
	fileName := ""
	if doc, ok := sub.(*waE2E.DocumentMessage); ok {
		fileName = doc.GetFileName()
	}
	return sub, fileName, nil
}
