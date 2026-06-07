package bot

import (
	"context"
	"fmt"
	"strings"
	"time"
	"whatsbridge/internal/db"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func StartSchedulerLoop() {
	for {
		time.Sleep(10 * time.Second)

		if GlobalClient == nil || !GlobalClient.IsConnected() || !GlobalClient.IsLoggedIn() {
			continue
		}

		now := db.NowDBTime()
		msgsToSend, err := db.GetPendingMessages(now)
		if err != nil {
			fmt.Printf("Scheduler error: %v\n", err)
			continue
		}

		for _, pending := range msgsToSend {
			db.UpdateScheduledMessageStatus(pending.ID, "processing")

			phone := strings.TrimPrefix(pending.Recipient, "+")
			jid := types.NewJID(phone, types.DefaultUserServer)
			msg := &waProto.Message{Conversation: proto.String(pending.Message)}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, err := GlobalClient.SendMessage(ctx, jid, msg)
			cancel()

			if err != nil {
				db.UpdateScheduledMessageStatus(pending.ID, "failed")
				db.LogMessageUsage(false)
				db.SaveMessage(phone, "out", pending.Message, "", "failed")
			} else {
				db.UpdateScheduledMessageStatus(pending.ID, "sent")
				db.LogMessageUsage(true)
				db.SaveMessage(phone, "out", pending.Message, "", "sent")
			}
		}
	}
}
