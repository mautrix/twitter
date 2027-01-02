package types

import (
	"encoding/json"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
)

type TwitterEvent interface {
	isTwitterEvent()
}

func (*Message) isTwitterEvent()                    {}
func (*WelcomeMessageCreate) isTwitterEvent()       {}
func (*MessageEdit) isTwitterEvent()                {}
func (*MessageDelete) isTwitterEvent()              {}
func (*MessageMarkAsSpam) isTwitterEvent()          {}
func (*MessageUnmarkAsSpam) isTwitterEvent()        {}
func (*MessageReactionCreate) isTwitterEvent()      {}
func (*MessageReactionDelete) isTwitterEvent()      {}
func (*ConversationCreate) isTwitterEvent()         {}
func (*ConversationDelete) isTwitterEvent()         {}
func (*ConversationJoin) isTwitterEvent()           {}
func (*ParticipantsJoin) isTwitterEvent()           {}
func (*ParticipantsLeave) isTwitterEvent()          {}
func (*ConversationAvatarUpdate) isTwitterEvent()   {}
func (*ConversationMetadataUpdate) isTwitterEvent() {}
func (*ConversationNameUpdate) isTwitterEvent()     {}
func (*ConversationRead) isTwitterEvent()           {}
func (*DisableNotifications) isTwitterEvent()       {}
func (*EnableNotifications) isTwitterEvent()        {}
func (*TrustConversation) isTwitterEvent()          {}
func (*EndAVBroadcast) isTwitterEvent()             {}
func (*PollingError) isTwitterEvent()               {}

type PollingError struct {
	Error  error
	IsAuth bool
	Gen    uint64
}

type RawTwitterEvent []byte

func (rte *RawTwitterEvent) UnmarshalJSON(data []byte) error {
	*rte = data
	return nil
}

type twitterEventContainer struct {
	Message                    *Message                    `json:"message,omitempty"`
	WelcomeMessageCreate       *WelcomeMessageCreate       `json:"welcome_message_create,omitempty"`
	MessageDelete              *MessageDelete              `json:"message_delete,omitempty"`
	MessageMarkAsSpam          *MessageMarkAsSpam          `json:"message_mark_as_spam,omitempty"`
	MessageUnmarkAsSpam        *MessageUnmarkAsSpam        `json:"message_unmark_as_spam,omitempty"`
	MessageEdit                *MessageEdit                `json:"message_edit,omitempty"`
	ReactionCreate             *MessageReactionCreate      `json:"reaction_create,omitempty"`
	ReactionDelete             *MessageReactionDelete      `json:"reaction_delete,omitempty"`
	ConversationCreate         *ConversationCreate         `json:"conversation_create,omitempty"`
	ConversationDelete         *ConversationDelete         `json:"remove_conversation,omitempty"`
	ConversationJoin           *ConversationJoin           `json:"join_conversation,omitempty"`
	ParticipantsJoin           *ParticipantsJoin           `json:"participants_join,omitempty"`
	ParticipantsLeave          *ParticipantsLeave          `json:"participants_leave,omitempty"`
	ConversationAvatarUpdate   *ConversationAvatarUpdate   `json:"conversation_avatar_update,omitempty"`
	ConversationMetadataUpdate *ConversationMetadataUpdate `json:"convo_metadata_update,omitempty"`
	ConversationNameUpdate     *ConversationNameUpdate     `json:"conversation_name_update,omitempty"`
	ConversationRead           *ConversationRead           `json:"conversation_read,omitempty"`
	DisableNotifications       *DisableNotifications       `json:"disable_notifications,omitempty"`
	EnableNotifications        *EnableNotifications        `json:"enable_notifications,omitempty"`
	TrustConversation          *TrustConversation          `json:"trust_conversation,omitempty"`
	EndAVBroadcast             *EndAVBroadcast             `json:"end_av_broadcast,omitempty"`
}

func (rte *RawTwitterEvent) Parse() (TwitterEvent, map[string]any, error) {
	var tec twitterEventContainer
	if err := json.Unmarshal(*rte, &tec); err != nil {
		return nil, nil, err
	}
	switch {
	case tec.Message != nil:
		return tec.Message, nil, nil
	case tec.WelcomeMessageCreate != nil:
		return tec.WelcomeMessageCreate, nil, nil
	case tec.MessageDelete != nil:
		return tec.MessageDelete, nil, nil
	case tec.MessageMarkAsSpam != nil:
		return tec.MessageMarkAsSpam, nil, nil
	case tec.MessageUnmarkAsSpam != nil:
		return tec.MessageUnmarkAsSpam, nil, nil
	case tec.MessageEdit != nil:
		return tec.MessageEdit, nil, nil
	case tec.ReactionCreate != nil:
		return tec.ReactionCreate, nil, nil
	case tec.ReactionDelete != nil:
		return tec.ReactionDelete, nil, nil
	case tec.ConversationCreate != nil:
		return tec.ConversationCreate, nil, nil
	case tec.ConversationDelete != nil:
		return tec.ConversationDelete, nil, nil
	case tec.ConversationJoin != nil:
		return tec.ConversationJoin, nil, nil
	case tec.ParticipantsJoin != nil:
		return tec.ParticipantsJoin, nil, nil
	case tec.ParticipantsLeave != nil:
		return tec.ParticipantsLeave, nil, nil
	case tec.ConversationAvatarUpdate != nil:
		return tec.ConversationAvatarUpdate, nil, nil
	case tec.ConversationMetadataUpdate != nil:
		return tec.ConversationMetadataUpdate, nil, nil
	case tec.ConversationNameUpdate != nil:
		return tec.ConversationNameUpdate, nil, nil
	case tec.ConversationRead != nil:
		return tec.ConversationRead, nil, nil
	case tec.DisableNotifications != nil:
		return tec.DisableNotifications, nil, nil
	case tec.EnableNotifications != nil:
		return tec.EnableNotifications, nil, nil
	case tec.TrustConversation != nil:
		return tec.TrustConversation, nil, nil
	case tec.EndAVBroadcast != nil:
		return tec.EndAVBroadcast, nil, nil
	default:
		var unrecognized map[string]any
		if err := json.Unmarshal(*rte, &unrecognized); err != nil {
			return nil, nil, err
		}
		return nil, unrecognized, nil
	}
}

func (rte *RawTwitterEvent) ParseWithErrorLog(log *zerolog.Logger) TwitterEvent {
	evt, unrecognized, err := rte.Parse()
	if err != nil {
		logEvt := log.Err(err)
		if log.GetLevel() == zerolog.TraceLevel {
			logEvt.RawJSON("entry_data", *rte)
		}
		logEvt.Msg("Failed to parse entry")
	} else if unrecognized != nil {
		logEvt := log.Warn().Strs("type_keys", shape.Keys(unrecognized))
		if log.GetLevel() == zerolog.TraceLevel {
			logEvt.Any("entry_data", unrecognized)
		}
		logEvt.Msg("Unrecognized entry type")
	} else {
		log.Trace().RawJSON("entry_data", *rte).Msg("Parsed entry")
		return evt
	}
	return nil
}
