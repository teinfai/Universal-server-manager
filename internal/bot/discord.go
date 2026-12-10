package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/teinfai/Universal-server-manager/internal/notify"
)

func (b *controller) discord(ctx context.Context, api notify.Discord) error {
	session, err := discordgo.New("Bot " + api.BotToken)
	if err != nil {
		return fmt.Errorf("cannot create Discord session")
	}
	session.Identify.Intents = discordgo.IntentsGuilds
	session.ShouldRetryOnRateLimit = false
	session.Client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	startup, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	channel, err := session.Channel(api.ChannelID, discordgo.WithContext(startup))
	if err != nil {
		return discordError("read configured channel", err)
	}
	if channel.GuildID == "" || (channel.Type != discordgo.ChannelTypeGuildText && channel.Type != discordgo.ChannelTypeGuildNews) {
		return fmt.Errorf("Discord commands require a server text channel")
	}
	endpoint := discordgo.EndpointAPI + "applications/@me"
	data, err := session.RequestWithBucketID(http.MethodGet, endpoint, nil, endpoint, discordgo.WithContext(startup))
	if err != nil {
		return discordError("identify bot application", err)
	}
	var app struct {
		ID                   string `json:"id"`
		InteractionsEndpoint string `json:"interactions_endpoint_url"`
	}
	if err := json.Unmarshal(data, &app); err != nil || app.ID == "" {
		return fmt.Errorf("Discord returned an invalid bot application")
	}
	if app.InteractionsEndpoint != "" {
		return fmt.Errorf("Discord Interactions Endpoint URL must be blank for USM")
	}
	for _, item := range b.commands {
		definition := &discordgo.ApplicationCommand{
			Type:        discordgo.ChatApplicationCommand,
			Name:        item.name,
			Description: item.description,
		}
		if item.setting {
			definition.Options = []*discordgo.ApplicationCommandOption{{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "settings",
				Description: "New settings. Leave blank to view the current settings and syntax.",
				MaxLength:   200,
			}}
		}
		if _, err := session.ApplicationCommandCreate(app.ID, channel.GuildID, definition, discordgo.WithContext(startup)); err != nil {
			return discordError("register /"+item.name, err)
		}
	}
	removeHandler := session.AddHandler(func(session *discordgo.Session, event *discordgo.InteractionCreate) {
		b.discordInteraction(ctx, session, api, app.ID, channel.GuildID, event.Interaction)
	})
	defer removeHandler()
	if err := session.Open(); err != nil {
		return discordError("open bot connection", err)
	}
	defer session.Close()
	<-ctx.Done()
	return nil
}

func (b *controller) discordInteraction(ctx context.Context, session *discordgo.Session, api notify.Discord, appID, guildID string, interaction *discordgo.Interaction) {
	if interaction == nil || interaction.AppID != appID {
		return
	}
	var name, argument, buttonID string
	switch data := interaction.Data.(type) {
	case discordgo.ApplicationCommandInteractionData:
		if _, ok := b.findCommand(data.Name); !ok {
			return
		}
		name = data.Name
		if option := data.GetOption("settings"); option != nil {
			argument, _ = option.Value.(string)
		}
	case discordgo.MessageComponentInteractionData:
		if !strings.HasPrefix(data.CustomID, "usm:") {
			return
		}
		buttonID = data.CustomID
	default:
		return
	}
	answer := func(response *discordgo.InteractionResponse) error {
		answerCtx, cancel := context.WithTimeout(ctx, 2400*time.Millisecond)
		defer cancel()
		return session.InteractionRespond(interaction, response, discordgo.WithContext(answerCtx))
	}
	private := func(text string) {
		if err := answer(&discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Content: text, Flags: discordgo.MessageFlagsEphemeral},
		}); err != nil {
			b.report(discordError("answer interaction", err))
		}
	}
	if interaction.GuildID != guildID || interaction.ChannelID != api.ChannelID || interaction.Member == nil || interaction.Member.User == nil || interaction.Member.User.Bot || interaction.Member.User.ID == "" {
		private("USM commands are available in the configured server channel.")
		return
	}
	actor := "discord:" + interaction.Member.User.ID
	if !b.start(func() {
		if err := answer(&discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredChannelMessageWithSource}); err != nil {
			b.report(discordError("acknowledge interaction", err))
			return
		}
		send := func(text string, rows [][]button) error {
			text = notify.Clip(text, 2000)
			components := make([]discordgo.MessageComponent, 0, len(rows))
			for _, row := range rows {
				var buttons []discordgo.MessageComponent
				for _, choice := range row {
					buttons = append(buttons, discordgo.Button{Label: choice.label, CustomID: choice.id, Style: discordgo.SecondaryButton})
				}
				components = append(components, discordgo.ActionsRow{Components: buttons})
			}
			sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, err := session.InteractionResponseEdit(interaction, &discordgo.WebhookEdit{
				Content:         &text,
				Components:      &components,
				AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}},
			}, discordgo.WithContext(sendCtx))
			if err != nil {
				return discordError("send command response", err)
			}
			return nil
		}
		finish := func(text string, _ [][]button) error {
			finishCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return api.Send(finishCtx, text)
		}
		if buttonID != "" {
			b.button(ctx, actor, buttonID, send, finish)
		} else {
			b.prepare(ctx, actor, name, argument, send)
		}
	}) {
		private("USM is busy. Try again shortly.")
	}
}

func discordError(operation string, err error) error {
	if rest, ok := err.(*discordgo.RESTError); ok && rest.Response != nil {
		return fmt.Errorf("Discord could not %s (HTTP %d)", operation, rest.Response.StatusCode)
	}
	return fmt.Errorf("Discord could not %s", operation)
}
