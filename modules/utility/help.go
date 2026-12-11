package utility

import (
	"github.com/amarnathcjd/gogram/telegram"
)

func handleHelp(m *telegram.NewMessage) error {
	helpText := `🤖 **Zeno Help**

**AI & Search**
• /ask <query or reply> — ask the AI, then tap Grok, Gemini or Subq to pick who answers (alias: /askai)
• /search <query or reply> — web search (Perplexity)
• @ask <query> — same as /ask
• /grok <prompt> — straight to Grok, no picker. Attached and replied files are shared with it by link
• Images and videos from the AI arrive as files. Tap "Send as media" under one to get it as a normal photo or video
• Reply to the bot — continues the AI chat
• Reply to text/media with /ask or @ask — that message is sent as context

**Storage**
• /s3 — show your bucket, or set it with endpoint=, bucket=, access_key=, secret_key=, region=, prefix=, public_base=
• /s3 clear — remove it
• /cookies — cookie count. Reply to a Netscape cookies.txt or JSON export to save them
• /cookies clear — wipe the browser profile
• /link — reply to a Telegram file. Uploads it to your bucket and replies with the link

**Downloader** (one task at a time, others queue)
• /download <url> [name] — stream a URL into your S3 bucket (aliases: /dl)
  m3u8 / YouTube / Instagram / similar → yt-dlp, then the bucket
• /fastdownload <url> [name] — aria2c 16 connections, saved here for Telegram upload (aliases: /fastdl, /fdl)
• /ytdlp <url> [name] — YouTube, Instagram, TikTok, or raw .m3u8, saved here (aliases: /ytdl). Uses your /cookies
• /rename <id> <new_name> — or reply to a completed task
• /upload <id> [auto|video|doc|file|audio|photo] — or reply (alias: /up)
  After a download, buttons pick the upload type
• /tasks — queue and recent jobs (aliases: /queue, /dlqueue)
• /cancel <id> — cancel a queued or running task

**Code**
• /code py|sh <code> — run Python or bash
• Reply to a code message with /code py|sh

**AFK**
• /afk [reason] — mark yourself away
• Send any message (except /afk) to come back

**Utilities**
• /math <expr> — math, units, currency, time
  KB/MB = bytes (1024). Use kbit/mbit for bits.
• /id — your user id (and chat id in groups)
• /help, /start — this list

**Admin**
• /logs [n] — last n container log lines (default 50)
• /allowai — allow this group, or reply to allow that user anywhere
• /noallowai — revoke this group, or reply to revoke that user
• /getmodel — current default / lite / image / highimage models
• /setmodel <default|lite|image|highimage> <model_name>
  lite = fallback after the default model fails 3×
• /getthinking — thinking level + stream flag for each model
• /setthinking [model] <minimal|low|medium|high|max|off|default>
  without a model it asks which one (Gemini, Subq, DeepSeek, Kimi, or all)
• /thinkstream [model] on|off — stream thoughts live in a collapsed quote
• /sudoers add|remove — this chat gets startup/shutdown broadcasts
• /pin [silent] — reply to a message to pin it
• /unpin — reply to a pinned message to unpin it

**Examples:**
• ` + "`/math 100 USD to INR`" + `
• ` + "`/math 10 km to miles`" + `
• ` + "`/math sqrt(144)`" + `
• ` + "`/search latest tech news`" + `
• ` + "`/ask write a python script to scrape google`" + `
• ` + "`/download https://example.com/file.mp4`" + `
• ` + "`/ytdlp https://youtube.com/watch?v=...`" + `
• ` + "`/setmodel default gemini-3.1-pro`" + `
• ` + "`/setmodel lite gemini-3.5-flash-lite`" + `
• ` + "`/setthinking high`" + `
• ` + "`/setthinking deepseek high`" + `
• ` + "`/thinkstream on`" + `
`

	m.Reply(helpText, &telegram.SendOptions{ParseMode: "Markdown"})
	return nil
}
