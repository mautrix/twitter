package response

import (
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

type InboxInitialStateResponse struct {
	InboxInitialState *TwitterInboxData `json:"inbox_initial_state,omitempty"`
}

type InboxTimelineResponse struct {
	InboxTimeline *TwitterInboxData `json:"inbox_timeline,omitempty"`
}

type Trusted struct {
	Status     types.PaginationStatus `json:"status,omitempty"`
	MinEntryID string                 `json:"min_entry_id,omitempty"`
}

type Untrusted struct {
	Status types.PaginationStatus `json:"status,omitempty"`
}

type InboxTimelines struct {
	Trusted   Trusted   `json:"trusted,omitempty"`
	Untrusted Untrusted `json:"untrusted,omitempty"`
}

type KeyRegistryState struct {
	Status types.PaginationStatus `json:"status,omitempty"`
}

type DMMessageDeleteMutationResponse struct {
	Data struct {
		DmMessageHideDelete string `json:"dm_message_hide_delete,omitempty"`
	} `json:"data,omitempty"`
}

type PinConversationResponse struct {
	Data struct {
		AddDmConversationLabelV3 struct {
			Typename  string `json:"__typename,omitempty"`
			LabelType string `json:"label_type,omitempty"`
			Timestamp int64  `json:"timestamp,omitempty"`
		} `json:"add_dm_conversation_label_v3,omitempty"`
	}
}

type UnpinConversationResponse struct {
	Data struct {
		DmConversationLabelDelete string `json:"dm_conversation_label_delete,omitempty"`
	} `json:"data,omitempty"`
}

type ReactionResponse struct {
	Data struct {
		DeleteDmReaction struct {
			Typename string `json:"__typename,omitempty"`
		} `json:"delete_dm_reaction,omitempty"`
		CreateDmReaction struct {
			Typename string `json:"__typename,omitempty"`
		} `json:"create_dm_reaction,omitempty"`
	} `json:"data,omitempty"`
}

type AddParticipantsResponse struct {
	Data struct {
		AddParticipants struct {
			Typename   string   `json:"__typename,omitempty"`
			AddedUsers []string `json:"added_users,omitempty"`
		} `json:"add_participants,omitempty"`
	} `json:"data,omitempty"`
}

type SendMessageMutationResponse struct {
	Data struct {
		XChatSendCreateMessageEvent struct {
			Typename            string `json:"__typename,omitempty"`
			EncodedMessageEvent string `json:"encoded_message_event,omitempty"`
		} `json:"xchat_send_create_message_event,omitempty"`
	} `json:"data,omitempty"`
	Errors []struct {
		Message string `json:"message,omitempty"`
	} `json:"errors,omitempty"`
}

type SendMessageEventMutationResponse struct {
	Data struct {
		XChatSendMessageEvent struct {
			Typename            string `json:"__typename,omitempty"`
			EncodedMessageEvent string `json:"encoded_message_event,omitempty"`
			ErrorCode           string `json:"error_code,omitempty"`
		} `json:"xchat_send_message_event,omitempty"`
	} `json:"data,omitempty"`
}

type GetDMUserUpdatesResponse struct {
	UserEvents *TwitterInboxData `json:"user_events,omitempty"`
}

type ConversationDMResponse struct {
	ConversationTimeline *TwitterInboxData `json:"conversation_timeline,omitempty"`
}
