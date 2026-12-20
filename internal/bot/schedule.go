package bot

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
)

type scheduleDraft struct {
	before, next config.Schedule
}

func (b *controller) openSchedule(actor string, send reply) {
	c, err := config.Load(b.configPath)
	if err != nil {
		b.reply(send, chatError(err), nil)
		return
	}
	b.showSchedule(actor, &scheduleDraft{before: c.Schedule, next: c.Schedule}, "", "", send)
}

func (b *controller) editSchedule(ctx context.Context, actor string, draft *scheduleDraft, action string, send reply) {
	op, value, _ := strings.Cut(action, ":")
	s := &draft.next
	switch op {
	case "patch":
		s.AutoPatch = !s.AutoPatch
	case "minor":
		s.AutoMinor = !s.AutoMinor
	case "major":
		s.AutoMajor = !s.AutoMajor
	case "time":
		b.showSchedule(actor, draft, value, "", send)
		return
	case "set":
		start, end, ok := strings.Cut(value, " ")
		if !ok || !config.ValidWindow(start, end) {
			b.showSchedule(actor, draft, "window", "Choose different start and end times.", send)
			return
		}
		s.Start, s.End = start, end
	case "back":
		b.prepare(ctx, actor, "menu", "", send)
		return
	case "save":
		title := "GitLab schedule saved"
		if *s == draft.before {
			current, err := config.Load(b.configPath)
			if err != nil {
				b.reply(send, chatError(err), nil)
				return
			}
			title = "No changes. Current GitLab schedule"
			s = &current.Schedule
		} else {
			if err := b.saveSchedule(actor, draft.before, *s); err != nil {
				b.showSchedule(actor, draft, "", chatError(err), send)
				return
			}
		}
		b.reply(send, title+"\n"+s.Summary(), [][]button{{{"Schedule", "usm:menu:schedule"}, {"Back", "usm:menu:menu"}}})
		return
	}
	b.showSchedule(actor, draft, "", "", send)
}

func (b *controller) showSchedule(actor string, draft *scheduleDraft, page, warning string, send reply) {
	token, ok := b.savePending(confirmation{actor: actor, draft: draft})
	if !ok {
		b.reply(send, "Too many requests. Open /schedule again shortly.", nil)
		return
	}
	text, rows := schedulePicker(draft.next, page)
	if page == "" && draft.next != draft.before {
		text += "\nUnsaved changes. Back discards them."
	}
	if warning != "" {
		text = warning + "\n\n" + text
	}
	for _, row := range rows {
		for i := range row {
			row[i].id = "usm:edit:" + token + ":" + row[i].id
		}
	}
	b.reply(send, text, rows)
}

func scheduleMenu(s config.Schedule) (string, [][]button) {
	toggle := func(label, id string, on bool) button {
		if on {
			return button{"✅ " + label + " Update · ON", id}
		}
		return button{"⚪ " + label + " Update · OFF", id}
	}
	text := "GitLab Schedule\n" + s.CheckTime() + "\nUpdate window: " + s.Start + "–" + s.End + "\n\nTap a switch to change automatic upgrades. Save within 5 minutes."
	return text, [][]button{
		{toggle("Patch", "patch", s.AutoPatch)},
		{toggle("Minor", "minor", s.AutoMinor)},
		{toggle("Major", "major", s.AutoMajor)},
		{{"Change Check Time", "time:window"}},
		{{"Save Settings", "save"}, {"Back", "back"}},
	}
}

func schedulePicker(s config.Schedule, value string) (string, [][]button) {
	if value == "" {
		return scheduleMenu(s)
	}
	if value == "window" {
		rows := [][]button{{{"Keep current · " + s.Start + "–" + s.End, "menu"}}}
		var presets []button
		for _, p := range [][2]string{{"02:00", "04:30"}, {"03:00", "05:00"}} {
			if p[0] != s.Start || p[1] != s.End {
				presets = append(presets, button{p[0] + "–" + p[1], "set:" + p[0] + " " + p[1]})
			}
		}
		rows = append(rows, presets, []button{{"Choose my own times", "time:start"}}, []button{{"Back to schedule", "menu"}})
		return "Choose the GitLab update window (" + s.Timezone + ").", rows
	}
	start, selection, _ := strings.Cut(value, "/")
	prompt := "Choose the start hour (24-hour clock)."
	current := button{"Keep current start · " + s.Start, "time:" + s.Start}
	if start != "start" {
		if _, err := time.Parse("15:04", start); err != nil || len(start) != 5 {
			return scheduleMenu(s)
		}
		prompt = "Starting at " + start + ". Choose the end hour (24-hour clock)."
		current = button{"Keep current end · " + s.End, "set:" + start + " " + s.End}
	}
	var rows [][]button
	replyChoices := func() (string, [][]button) {
		return prompt, append([][]button{{current}}, rows...)
	}
	add := func(label, id string, columns int) {
		if id == current.id {
			return
		}
		if len(rows) == 0 || len(rows[len(rows)-1]) == columns {
			rows = append(rows, nil)
		}
		last := len(rows) - 1
		rows[last] = append(rows[last], button{label, id})
	}
	if selection == "" {
		for hour := range 24 {
			h := fmt.Sprintf("%02d", hour)
			add(h, "time:"+start+"/"+h, 6)
		}
	} else {
		hour, more, _ := strings.Cut(selection, "/")
		if _, err := time.Parse("15", hour); err != nil || len(hour) != 2 {
			return scheduleMenu(s)
		}
		prompt = "Choose the start time."
		if start != "start" {
			prompt = "Starting at " + start + ". Choose the end time."
		}
		if more == "all" {
			for m := 0; m < 60; m += 10 {
				label := fmt.Sprintf("%s:%02d–%s:%02d", hour, m, hour, m+9)
				add(label, fmt.Sprintf("time:%s/%s/%d", start, hour, m/10), 2)
			}
			rows = append(rows, []button{{"Back to times", "time:" + start + "/" + hour}})
			return replyChoices()
		}
		first, limit, step, columns := 0, 60, 15, 4
		if more != "" {
			tens, err := strconv.Atoi(more)
			if err != nil || len(more) != 1 || tens < 0 || tens > 5 {
				return scheduleMenu(s)
			}
			first, limit, step, columns = tens*10, tens*10+10, 1, 5
		}
		for minute := first; minute < limit; minute += step {
			at := fmt.Sprintf("%s:%02d", hour, minute)
			id := "time:" + at
			if start != "start" {
				id = "set:" + start + " " + at
			}
			add(at, id, columns)
		}
		if more == "" {
			rows = append(rows, []button{{"More minutes", "time:" + start + "/" + hour + "/all"}})
		}
	}
	rows = append(rows, []button{{"Back to schedule", "menu"}})
	return replyChoices()
}
