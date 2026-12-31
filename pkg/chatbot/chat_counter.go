package chatbot

// ChatCounter is the write side of the per-tick chat-message tally that lands
// in viewer_samples.chat_messages. The chatbot only ever increments it; the
// session tick drains it (pkg/users), and cmd/tripbot hands the same
// viewstats.MessageCounter to both sides.
type ChatCounter interface {
	// Add counts one inbound chat message.
	Add()
}

// IgnoreList answers whether a sender is on the bot's ignore list, by platform
// user id or display name.
type IgnoreList interface {
	Ignored(userID, username string) bool
}
