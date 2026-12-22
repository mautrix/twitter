package endpoints

// TODO fix variable name casing

const (
	TWITTER_BASE_HOST = "twitter.com"
	TWITTER_BASE_URL  = "https://" + TWITTER_BASE_HOST

	BASE_HOST                      = "x.com"
	BASE_URL                       = "https://" + BASE_HOST
	BASE_LOGIN_URL                 = BASE_URL + "/login"
	BASE_FLOW_LOGIN_URL            = BASE_URL + "/i/flow/login"
	BASE_MESSAGES_URL              = BASE_URL + "/messages"
	ACCOUNT_ACCESS_PATH            = "/account/access"
	ACCOUNT_ACCESS_URL             = BASE_URL + ACCOUNT_ACCESS_PATH
	BASE_LOGOUT_URL                = BASE_URL + "/logout"
	BASE_NOTIFICATION_SETTINGS_URL = BASE_URL + "/settings/push_notifications"
	JETFUEL_BASE_URL               = "https://jf.x.com"
	JETFUEL_LOGIN_DOCUMENT_URL     = BASE_URL + "/i/jfapi" + JETFUEL_LOGIN_PATH

	API_BASE_HOST = "api.x.com"
	API_BASE_URL  = "https://" + API_BASE_HOST

	INBOX_INITIAL_STATE_URL            = BASE_URL + "/i/api/1.1/dm/inbox_initial_state.json"
	DM_USER_UPDATES_URL                = BASE_URL + "/i/api/1.1/dm/user_updates.json"
	TRUSTED_INBOX_TIMELINE_URL         = BASE_URL + "/i/api/1.1/dm/inbox_timeline/trusted.json"
	ACCEPT_CONVERSATION_URL            = BASE_URL + "/i/api/1.1/dm/conversation/%s/accept.json"
	CONVERSATION_MARK_READ_URL         = BASE_URL + "/i/api/1.1/dm/conversation/%s/mark_read.json"
	GRAPHQL_MESSAGE_DELETION_MUTATION  = BASE_URL + "/i/api/graphql/BJ6DtxA2llfjnRoRjaiIiw/DMMessageDeleteMutation"
	SEARCH_TYPEAHEAD_URL               = BASE_URL + "/i/api/1.1/search/typeahead.json"
	DM_PERMISSIONS_URL                 = BASE_URL + "/i/api/1.1/dm/permissions.json"
	SEND_DM_URL                        = BASE_URL + "/i/api/1.1/dm/new2.json"
	CONVERSATION_FETCH_MESSAGES_URL    = BASE_URL + "/i/api/1.1/dm/conversation/%s.json"
	DELETE_CONVERSATION_URL            = BASE_URL + "/i/api/1.1/dm/conversation/%s/delete.json"
	UPDATE_CONVERSATION_AVATAR_URL     = BASE_URL + "/i/api/1.1/dm/conversation/%s/update_avatar.json"
	UPDATE_CONVERSATION_NAME_URL       = BASE_URL + "/i/api/1.1/dm/conversation/%s/update_name.json"
	UPDATE_PROFILE_IMAGE_URL           = BASE_URL + "/i/api/1.1/account/update_profile_image.json"
	UPDATE_PROFILE_URL                 = BASE_URL + "/i/api/1.1/account/update_profile.json"
	BASE_SETTINGS_PROFILE_URL          = BASE_URL + "/settings/profile"
	PIN_CONVERSATION_URL               = BASE_URL + "/i/api/graphql/o0aymgGiJY-53Y52YSUGVA/DMPinnedInboxAppend_Mutation"
	UNPIN_CONVERSATION_URL             = BASE_URL + "/i/api/graphql/_TQxP2Rb0expwVP9ktGrTQ/DMPinnedInboxDelete_Mutation"
	GET_PINNED_CONVERSATIONS_URL       = BASE_URL + "/i/api/graphql/_gBQBgClVuMQb8efxWkbbQ/DMPinnedInboxQuery"
	ADD_PARTICIPANTS_URL               = BASE_URL + "/i/api/graphql/oBwyQ0_xVbAQ8FAyG0pCRA/AddParticipantsMutation"
	ADD_REACTION_URL                   = BASE_URL + "/i/api/graphql/VyDyV9pC2oZEj6g52hgnhA/useDMReactionMutationAddMutation"
	REMOVE_REACTION_URL                = BASE_URL + "/i/api/graphql/bV_Nim3RYHsaJwMkTXJ6ew/useDMReactionMutationRemoveMutation"
	SEND_TYPING_NOTIFICATION           = BASE_URL + "/i/api/graphql/HL96-xZ3Y81IEzAdczDokg/useTypingNotifierMutation"
	GENERATE_XCHAT_TOKEN_MUTATION_URL  = API_BASE_URL + "/graphql/Qh3fZRjPPtPoHYR_2sCZsA/GenerateXChatTokenMutation"
	SEND_MESSAGE_MUTATION_URL          = API_BASE_URL + "/graphql/TWRPP7gnKwV_R8-tE-Dd3Q/SendMessageCreateMutation"
	SEND_MESSAGE_EVENT_MUTATION_URL    = API_BASE_URL + "/graphql/G7WwJGKvTBVb-BXhZNSVMw/SendMessageEventMutation"
	DELETE_MESSAGE_MUTATION_URL        = API_BASE_URL + "/graphql/4gsDQKEmYkOtvsSIpHXdQA/DeleteMessageMutation"
	ACCEPT_MESSAGE_REQUEST_URL         = API_BASE_URL + "/graphql/4YtAUhUwROL6ejia63Lj6Q/AcceptMessageRequestMutation"
	EDIT_GROUP_CONVERSATION_URL        = API_BASE_URL + "/graphql/r2vVejQICfaWiPDV_5p44A/EditGroupConversationMutation"
	ADD_GROUP_ADMIN_URL                = API_BASE_URL + "/graphql/1RrduaHSFpenZuOQzgSZqA/AddAsAdminMutation"
	REMOVE_GROUP_ADMIN_URL             = API_BASE_URL + "/graphql/i3RDeN7PE4lDpu7dpPjbZw/RemoveAsAdminMutation"
	ADD_GROUP_MEMBERS_URL              = API_BASE_URL + "/graphql/ygL_9juTllEGdCTCZNnFqw/AddGroupMembersMutation"
	REMOVE_GROUP_MEMBERS_URL           = API_BASE_URL + "/graphql/Lnm2b8oz4dnV8V-RtP1SYA/RemoveFromGroupMutation"
	ADD_CONVERSATION_KEYS_URL          = API_BASE_URL + "/graphql/F29KnUNMCNhCDFDgJhdhyA/AddEncryptedConversationKeysMutation"
	MUTE_CONVERSATION_URL              = API_BASE_URL + "/graphql/9hq3baCBRMAG9JuLtb0ubg/MuteConversationMutation"
	UNMUTE_CONVERSATION_URL            = API_BASE_URL + "/graphql/UCN8vZu2Mui2iDY0MSYfLA/UnmuteConversationMutation"
	UPDATE_CONVERSATION_TTL_URL        = API_BASE_URL + "/graphql/Gu3kCEwNN2V-Az8NDk30Zg/UpdateConversationTTLMutation"
	REMOVE_CONVERSATION_TTL_URL        = API_BASE_URL + "/graphql/EqSXvxskUyw99ARuIbhYlg/RemoveConversationTTLMutation"
	DELETE_CONVERSATION_MUTATION_URL   = API_BASE_URL + "/graphql/9nsAnKrQvpifR3UmdtIdOg/ConversationDeletion"
	DM_BLOCK_MUTATION_URL              = API_BASE_URL + "/graphql/8OFwIC6-G-KVg4LCu7V0oQ/DmBlockMutation"
	DM_UNBLOCK_MUTATION_URL            = API_BASE_URL + "/graphql/cuEZmoGT48VdcfOLHXj1zA/DmUnblockMutation"
	GET_INITIAL_XCHAT_PAGE_QUERY_URL   = API_BASE_URL + "/graphql/CXJ0arxEfWa5ey3fpUd0zQ/GetInitialXChatPageQuery"
	GET_INBOX_PAGE_REQUEST_QUERY_URL   = API_BASE_URL + "/graphql/Hv18nE2Cg6YZJNcRVLGT-g/GetInboxPageRequestQuery"
	GET_MESSAGE_EVENTS_PAGE_QUERY_URL  = API_BASE_URL + "/graphql/4ycZci90oaiMC69_0mxl2w/GetMessageEventsPageQuery"
	GET_INBOX_PAGE_CONV_DATA_QUERY_URL = API_BASE_URL + "/graphql/4Jn5lELjrWZ-SYDxOx-S2A/GetInboxPageConversationDataQuery"
	GET_USERS_BY_IDS_FOR_XCHAT_URL     = API_BASE_URL + "/graphql/Z5JAtnND9clU-zWgoUTvLg/GetUsersByIdsForXChat"
	GET_CONVERSATION_PAGE_QUERY_URL    = API_BASE_URL + "/graphql/GX9ZijkxG8AqRMQVD7hMnQ/GetConversationPageQuery"
	GET_PUBLIC_KEYS_QUERY_URL          = API_BASE_URL + "/graphql/C-YphxeIcPLOGtFNGhkuOw/GetPublicKeysQuery"
	ADD_XCHAT_PUBLIC_KEY_MUTATION_HASH = "CQsk6GRuWAVabyXqqEG1sA"
	ADD_XCHAT_PUBLIC_KEY_MUTATION_URL  = API_BASE_URL + "/graphql/" + ADD_XCHAT_PUBLIC_KEY_MUTATION_HASH + "/AddXChatPublicKeyMutation"

	XCHAT_WEBSOCKET_URL = "wss://chat-ws.x.com/ws"

	INITIALIZE_XCHAT_MEDIA_UPLOAD_URL = API_BASE_URL + "/graphql/6M543IPabOfZm7-yyIczdw/InitializeXChatMediaUploadMutation"
	FINALIZE_XCHAT_MEDIA_UPLOAD_URL   = API_BASE_URL + "/graphql/3O4jPQ2hwW9LbqCc-wFmqA/FinalizeXChatMediaUploadMutation"
	TON_UPLOAD_BASE_URL               = "https://ton.x.com"
	XCHAT_MEDIA_BASE_URL              = TON_UPLOAD_BASE_URL + "/i/ton/data/xchat_media"

	JOT_CLIENT_EVENT_URL = API_BASE_URL + "/1.1/jot/client_event.json"
	JOT_CES_P2_URL       = API_BASE_URL + "/1.1/jot/ces/p2"
	VIEWER_CONTEXT_URL   = API_BASE_URL + "/1.1/graphql/viewer_context.json"
	TWEET_OEMBED_URL     = "https://publish.twitter.com/oembed"

	GUEST_ACTIVATE_URL                  = API_BASE_URL + "/1.1/guest/activate.json"
	ONBOARDING_TASK_URL                 = API_BASE_URL + "/1.1/onboarding/task.json"
	ONBOARDING_LOGIN_TASK_URL           = ONBOARDING_TASK_URL + "?flow_name=login"
	JETFUEL_LANDING_PATH                = "/onboarding/web/landing"
	JETFUEL_LOGIN_PATH                  = "/onboarding/web?mode=login"
	JETFUEL_BEGIN_LOGIN_PATH            = "/onboarding/web/actions/begin_login"
	JETFUEL_BEGIN_SIGNUP_SSO_PATH       = "/onboarding/web/actions/begin_signup_sso"
	JETFUEL_LOGIN_ENTER_PASSWORD_PATH   = "/onboarding/web/actions/login_enter_password"
	JETFUEL_BEGIN_TWO_FACTOR_AUTH_PATH  = "/onboarding/web/actions/begin_two_factor_auth"
	JETFUEL_FINISH_TWO_FACTOR_AUTH_PATH = "/onboarding/web/actions/finish_two_factor_auth"

	PIPELINE_EVENTS_URL = API_BASE_URL + "/live_pipeline/events"
	PIPELINE_UPDATE_URL = API_BASE_URL + "/1.1/live_pipeline/update_subscriptions"

	UPLOAD_BASE_HOST = "upload.x.com"
	UPLOAD_BASE_URL  = "https://" + UPLOAD_BASE_HOST
	UPLOAD_MEDIA_URL = UPLOAD_BASE_URL + "/i/media/upload.json"

	NOTIFICATION_SETTINGS_URL = BASE_URL + "/i/api/1.1/notifications/settings"
	NOTIFICATION_LOGIN_URL    = NOTIFICATION_SETTINGS_URL + "/login.json"
	NOTIFICATION_LOGOUT_URL   = NOTIFICATION_SETTINGS_URL + "/logout.json"
	NOTIFICATION_CHECKIN_URL  = NOTIFICATION_SETTINGS_URL + "/checkin.json"
	NOTIFICATION_SAVE_URL     = NOTIFICATION_SETTINGS_URL + "/save.json"
)
