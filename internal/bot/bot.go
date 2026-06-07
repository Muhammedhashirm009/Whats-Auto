package bot

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"whatsbridge/internal/db"

	"github.com/h2non/filetype"
	_ "github.com/lib/pq"
	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

var GlobalClient *whatsmeow.Client
var CurrentQR string
var QRMutex sync.Mutex
var QRExpired bool
var container *sqlstore.Container

func EventHandler(evt interface{}) {
	switch v := evt.(type) {
	case *events.Message:
		// Ignore messages we sent ourselves (prevents reply loops).
		if v.Info.IsFromMe {
			return
		}

		// Only auto-reply to personal 1:1 chats.
		//
		// In a group, whatsmeow sets v.Info.Sender to the individual
		// participant's personal JID while v.Info.Chat is the group JID
		// (@g.us). Relying on the sender alone would make the bot DM anyone
		// who posts a keyword in a group. Filter on the CHAT instead, which
		// is the actual conversation the message belongs to.
		if !isPersonalChat(v.Info.Chat, v.Info.IsGroup) {
			return
		}

		// Extract message text from various message types
		msgText := ""
		if v.Message.GetConversation() != "" {
			msgText = v.Message.GetConversation()
		} else if v.Message.GetExtendedTextMessage() != nil {
			msgText = v.Message.GetExtendedTextMessage().GetText()
		} else if v.Message.GetImageMessage() != nil {
			msgText = v.Message.GetImageMessage().GetCaption()
		} else if v.Message.GetVideoMessage() != nil {
			msgText = v.Message.GetVideoMessage().GetCaption()
		} else if v.Message.GetDocumentMessage() != nil {
			msgText = v.Message.GetDocumentMessage().GetCaption()
		}

		if msgText != "" {
			fmt.Printf("Received a message from %s: %s\n", v.Info.Sender.User, msgText)
			// Persist the incoming message so it shows in the chat UI.
			db.SaveMessage(v.Info.Chat.User, "in", msgText, "", "received")
			// Reply within the same chat. For a personal DM the chat JID is
			// the recipient, which is exactly who we want to respond to.
			go ProcessIncomingMessage(v.Info.Chat, msgText)
		}
	}
}

// isPersonalChat reports whether a message belongs to a direct, one-on-one
// conversation (as opposed to a group, broadcast/status, or newsletter).
func isPersonalChat(chat types.JID, isGroup bool) bool {
	if isGroup {
		return false
	}
	switch chat.Server {
	case types.DefaultUserServer, types.HiddenUserServer:
		// s.whatsapp.net (phone-number JID) or lid (hidden-user JID) — both
		// represent a single contact in a direct chat.
		return true
	default:
		// g.us (group), broadcast (status/broadcast lists), newsletter, etc.
		return false
	}
}

func InitWhatsApp() {
	waPostgresDSN := os.Getenv("WA_POSTGRES_DSN")
	if waPostgresDSN == "" {
		log.Fatal("WA_POSTGRES_DSN environment variable is required")
	}

	dbLog := waLog.Stdout("Database", "WARN", true)
	var err error

	// Retry database initialization until it succeeds
	for {
		container, err = sqlstore.New(context.Background(), "postgres", waPostgresDSN, dbLog)
		if err == nil {
			break
		}
		log.Printf("Failed to open WhatsApp store DB, retrying in 5s: %v", err)
		time.Sleep(5 * time.Second)
	}

	log.Println("WhatsApp session store (PostgreSQL) initialized successfully.")
	StartClient()
}

func StartClient() {
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		log.Printf("Failed to get device store: %v", err)
		return
	}

	clientLog := waLog.Stdout("Client", "WARN", true)
	client := whatsmeow.NewClient(deviceStore, clientLog)
	client.AddEventHandler(EventHandler)

	if client.Store.ID == nil {
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			log.Printf("WhatsApp connect failed (no internet?), will retry in background: %v", err)
			GlobalClient = client
			go retryConnect(client)
			return
		}
		go func() {
			loggedIn := false
			for evt := range qrChan {
				if evt.Event == "code" {
					QRMutex.Lock()
					CurrentQR = evt.Code
					QRExpired = false
					QRMutex.Unlock()
					qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
					fmt.Println("\nPlease scan the QR code on the web dashboard or here to log in.")
				} else {
					fmt.Println("Login event:", evt.Event)
					if evt.Event == "success" {
						QRMutex.Lock()
						CurrentQR = ""
						QRExpired = false
						QRMutex.Unlock()
						loggedIn = true
					}
				}
			}
			// QR channel closed — if not logged in, mark as expired and stop
			if !loggedIn {
				log.Println("QR code expired. Click 'Start QR Scan' in the dashboard to generate new codes.")
				QRMutex.Lock()
				CurrentQR = ""
				QRExpired = true
				QRMutex.Unlock()
				client.Disconnect()
			}
		}()
	} else {
		err = client.Connect()
		if err != nil {
			log.Printf("WhatsApp connect failed (no internet?), will retry in background: %v", err)
			GlobalClient = client
			go retryConnect(client)
			return
		}
		fmt.Println("Successfully connected to WhatsApp!")
	}

	GlobalClient = client
}

// retryConnect keeps trying to connect to WhatsApp servers until successful.
// This handles the case where the app starts before internet is available.
func retryConnect(client *whatsmeow.Client) {
	for {
		time.Sleep(15 * time.Second)

		if client.IsConnected() {
			log.Println("WhatsApp client is now connected.")
			return
		}

		log.Println("Retrying WhatsApp connection...")
		err := client.Connect()
		if err != nil {
			log.Printf("Retry failed: %v", err)
			continue
		}

		log.Println("WhatsApp connection established on retry!")
		return
	}
}

func RestartBot() {
	if GlobalClient != nil {
		GlobalClient.Disconnect()
	}
	StartClient()
}

// StartQRScan resets the expired state and restarts the client to generate fresh QR codes.
// Called from the dashboard "Start QR Scan" button.
func StartQRScan() {
	QRMutex.Lock()
	QRExpired = false
	CurrentQR = ""
	QRMutex.Unlock()

	if GlobalClient != nil {
		GlobalClient.Disconnect()
	}
	StartClient()
}

func Logout() error {
	if GlobalClient == nil {
		return fmt.Errorf("client not initialized")
	}

	err := GlobalClient.Logout(context.Background())
	if err != nil {
		return err
	}

	QRMutex.Lock()
	CurrentQR = ""
	QRMutex.Unlock()

	RestartBot()
	return nil
}

func SendTextMessage(to string, message string) error {
	if GlobalClient == nil || !GlobalClient.IsConnected() {
		return fmt.Errorf("client not connected")
	}

	phone := strings.ReplaceAll(strings.ReplaceAll(to, "+", ""), " ", "")
	jid := types.NewJID(phone, types.DefaultUserServer)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := GlobalClient.SendMessage(ctx, jid, &waProto.Message{
		Conversation: proto.String(message),
	})
	go db.LogMessageUsage(err == nil)
	db.SaveMessage(phone, "out", message, "", sendStatus(err))
	return err
}

// sendStatus maps a send error to a stored message status.
func sendStatus(err error) string {
	if err != nil {
		return "failed"
	}
	return "sent"
}

// SendTextMessageToJID sends a text message directly using a full JID (preserves @lid or @s.whatsapp.net).
func SendTextMessageToJID(jid types.JID, message string) error {
	if GlobalClient == nil || !GlobalClient.IsConnected() {
		return fmt.Errorf("client not connected")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := GlobalClient.SendMessage(ctx, jid, &waProto.Message{
		Conversation: proto.String(message),
	})
	go db.LogMessageUsage(err == nil)
	db.SaveMessage(jid.User, "out", message, "", sendStatus(err))
	return err
}

func SendMediaMessage(to string, filePath string, caption string) error {
	if GlobalClient == nil || !GlobalClient.IsConnected() {
		return fmt.Errorf("client not connected")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("failed to read file: %v", err)
	}

	kind, _ := filetype.Match(data)
	var mediaType whatsmeow.MediaType
	if kind.MIME.Type == "image" {
		mediaType = whatsmeow.MediaImage
	} else if kind.MIME.Type == "video" {
		mediaType = whatsmeow.MediaVideo
	} else if kind.MIME.Type == "audio" {
		mediaType = whatsmeow.MediaAudio
	} else {
		mediaType = whatsmeow.MediaDocument
	}

	uploadResp, err := GlobalClient.Upload(context.Background(), data, mediaType)
	if err != nil {
		return fmt.Errorf("failed to upload media: %v", err)
	}

	var msg *waProto.Message
	switch mediaType {
	case whatsmeow.MediaImage:
		msg = &waProto.Message{
			ImageMessage: &waProto.ImageMessage{
				Caption:       proto.String(caption),
				Mimetype:      proto.String(kind.MIME.Value),
				URL:           proto.String(uploadResp.URL),
				DirectPath:    proto.String(uploadResp.DirectPath),
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	case whatsmeow.MediaVideo:
		msg = &waProto.Message{
			VideoMessage: &waProto.VideoMessage{
				Caption:       proto.String(caption),
				Mimetype:      proto.String(kind.MIME.Value),
				URL:           proto.String(uploadResp.URL),
				DirectPath:    proto.String(uploadResp.DirectPath),
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	case whatsmeow.MediaDocument:
		msg = &waProto.Message{
			DocumentMessage: &waProto.DocumentMessage{
				Caption:       proto.String(caption),
				Mimetype:      proto.String(kind.MIME.Value),
				FileName:      proto.String(filepath.Base(filePath)),
				URL:           proto.String(uploadResp.URL),
				DirectPath:    proto.String(uploadResp.DirectPath),
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	case whatsmeow.MediaAudio:
		msg = &waProto.Message{
			AudioMessage: &waProto.AudioMessage{
				Mimetype:      proto.String(kind.MIME.Value),
				URL:           proto.String(uploadResp.URL),
				DirectPath:    proto.String(uploadResp.DirectPath),
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	}

	phone := strings.ReplaceAll(strings.ReplaceAll(to, "+", ""), " ", "")
	jid := types.NewJID(phone, types.DefaultUserServer)
	return SendMediaMessageToJID(jid, msg)
}

// SendMediaMessageToJID sends a media message using a full JID (preserves @lid or @s.whatsapp.net).
func SendMediaMessageToJID(jid types.JID, msg *waProto.Message) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := GlobalClient.SendMessage(ctx, jid, msg)
	go db.LogMessageUsage(err == nil)
	db.SaveMessage(jid.User, "out", mediaCaption(msg), "", sendStatus(err))
	return err
}

// mediaCaption extracts a human-readable caption/label from a media message
// for storage in chat history.
func mediaCaption(msg *waProto.Message) string {
	switch {
	case msg.GetImageMessage() != nil:
		if c := msg.GetImageMessage().GetCaption(); c != "" {
			return c
		}
		return "[image]"
	case msg.GetVideoMessage() != nil:
		if c := msg.GetVideoMessage().GetCaption(); c != "" {
			return c
		}
		return "[video]"
	case msg.GetDocumentMessage() != nil:
		if c := msg.GetDocumentMessage().GetCaption(); c != "" {
			return c
		}
		return "[document]"
	case msg.GetAudioMessage() != nil:
		return "[audio]"
	default:
		return "[media]"
	}
}

// SendMediaMessageFromFile builds a media message from a file and sends via JID.
func SendMediaMessageFromFile(jid types.JID, filePath string, caption string) error {
	if GlobalClient == nil || !GlobalClient.IsConnected() {
		return fmt.Errorf("client not connected")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("failed to read file: %v", err)
	}

	kind, _ := filetype.Match(data)
	var mediaType whatsmeow.MediaType
	if kind.MIME.Type == "image" {
		mediaType = whatsmeow.MediaImage
	} else if kind.MIME.Type == "video" {
		mediaType = whatsmeow.MediaVideo
	} else if kind.MIME.Type == "audio" {
		mediaType = whatsmeow.MediaAudio
	} else {
		mediaType = whatsmeow.MediaDocument
	}

	uploadResp, err := GlobalClient.Upload(context.Background(), data, mediaType)
	if err != nil {
		return fmt.Errorf("failed to upload media: %v", err)
	}

	var msg *waProto.Message
	switch mediaType {
	case whatsmeow.MediaImage:
		msg = &waProto.Message{
			ImageMessage: &waProto.ImageMessage{
				Caption:       proto.String(caption),
				Mimetype:      proto.String(kind.MIME.Value),
				URL:           proto.String(uploadResp.URL),
				DirectPath:    proto.String(uploadResp.DirectPath),
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	case whatsmeow.MediaVideo:
		msg = &waProto.Message{
			VideoMessage: &waProto.VideoMessage{
				Caption:       proto.String(caption),
				Mimetype:      proto.String(kind.MIME.Value),
				URL:           proto.String(uploadResp.URL),
				DirectPath:    proto.String(uploadResp.DirectPath),
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	case whatsmeow.MediaDocument:
		msg = &waProto.Message{
			DocumentMessage: &waProto.DocumentMessage{
				Caption:       proto.String(caption),
				Mimetype:      proto.String(kind.MIME.Value),
				FileName:      proto.String(filepath.Base(filePath)),
				URL:           proto.String(uploadResp.URL),
				DirectPath:    proto.String(uploadResp.DirectPath),
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	case whatsmeow.MediaAudio:
		msg = &waProto.Message{
			AudioMessage: &waProto.AudioMessage{
				Mimetype:      proto.String(kind.MIME.Value),
				URL:           proto.String(uploadResp.URL),
				DirectPath:    proto.String(uploadResp.DirectPath),
				MediaKey:      uploadResp.MediaKey,
				FileEncSHA256: uploadResp.FileEncSHA256,
				FileSHA256:    uploadResp.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	}

	return SendMediaMessageToJID(jid, msg)
}
