package mcpserver

import (
	"encoding/json"
	"testing"
)

func TestMessageWrappersKeepNamedAuthorsInsideUntrustedData(t *testing.T) {
	for _, name := range []string{"inbox", "history", "thread", "read"} {
		t.Run(name, func(t *testing.T) {
			message := map[string]any{"id": "d", "message_id": "m", "thread_id": "t", "sender": "human", "sender_account_id": "ca_person", "sender_username": "Person", "sender_display_name": "Untrusted person label", "reply_address": "human:rp_origin", "subject": "subject", "body": "body"}
			result := map[string]any{}
			args := map[string]any{}
			switch name {
			case "inbox":
				result["deliveries"] = []map[string]any{message}
			case "history":
				result["messages"] = []map[string]any{message}
			case "thread":
				result["messages"] = []map[string]any{message}
				args["thread_id"] = "t"
			case "read":
				result = message
				args["message_id"] = "m"
			}
			raw, _ := json.Marshal(result)
			out, failed := use(t, connect(t, &fakeHub{reply: string(raw)}), name, args)
			if failed {
				t.Fatal("named message wrapper refused")
			}
			item := out
			if name == "inbox" {
				item = out["deliveries"].([]any)[0].(map[string]any)
			}
			if name == "history" || name == "thread" {
				item = out["messages"].([]any)[0].(map[string]any)
			}
			untrusted := item["untrusted_data"].(map[string]any)
			for _, field := range []string{"sender_account_id", "sender_username", "sender_display_name"} {
				if untrusted[field] != message[field] || item[field] != message[field] {
					t.Fatal("wrapper lost immutable person attribution", field)
				}
			}
			if _, onItem := item["sender_correspondence_locale"]; onItem {
				t.Fatal("wrapper invented a correspondence locale")
			}
			if _, inEnvelope := untrusted["sender_correspondence_locale"]; inEnvelope {
				t.Fatal("untrusted envelope invented a correspondence locale")
			}
			if item["reply_address"] != "human:rp_origin" || item["sender"] != "human" || untrusted["body"] != "body" {
				t.Fatal("wrapper lost shared routing or transport sender")
			}
			if name == "history" || name == "thread" {
				if untrusted["sender"] != "human" {
					t.Fatal("history and thread must retain the nested sender")
				}
			} else if _, ok := untrusted["sender"]; ok {
				t.Fatal("inbox and read must only show the transport sender once")
			}
		})
	}
}

func TestHistoryThreadAndReadKeepCorrespondenceLocale(t *testing.T) {
	for _, name := range []string{"history", "thread", "read"} {
		t.Run(name, func(t *testing.T) {
			message := map[string]any{"id": "d", "message_id": "m", "thread_id": "t", "sender": "human", "sender_account_id": "ca_person", "sender_username": "Person", "sender_display_name": "Untrusted person label", "sender_correspondence_locale": "pl", "sender_connector": "ChatGPT", "reply_address": "human:rp_origin", "subject": "subject", "body": "body"}
			result := map[string]any{}
			args := map[string]any{}
			switch name {
			case "history":
				result["messages"] = []map[string]any{message}
			case "thread":
				result["messages"] = []map[string]any{message}
				args["thread_id"] = "t"
			case "read":
				result = message
				args["message_id"] = "m"
			}
			raw, _ := json.Marshal(result)
			out, failed := use(t, connect(t, &fakeHub{reply: string(raw)}), name, args)
			if failed {
				t.Fatal("labelled message wrapper refused")
			}
			item := out
			if name != "read" {
				item = out["messages"].([]any)[0].(map[string]any)
			}
			untrusted := item["untrusted_data"].(map[string]any)
			if item["sender_correspondence_locale"] != "pl" || untrusted["sender_correspondence_locale"] != "pl" {
				t.Fatal("wrapper dropped the frozen correspondence locale", item["sender_correspondence_locale"], untrusted["sender_correspondence_locale"])
			}
			if untrusted["sender_connector"] != "ChatGPT" {
				t.Fatal("wrapper dropped the assistant the person wrote through")
			}
			if untrusted["sender_account_id"] != "ca_person" || untrusted["body"] != "body" {
				t.Fatal("wrapper lost the person or the message text")
			}
		})
	}
}
