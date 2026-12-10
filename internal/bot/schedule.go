package bot

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
)

func (b *controller) schedulePicker(value string, send reply) {
	c, err := config.Load(b.configPath)
	if err != nil {
		b.reply(send, chatError(err), nil)
		return
	}
	s := c.Schedule
	if value == "keep" {
		b.reply(send, "Current "+s.Summary(), nil)
		return
	}
	if value == "" {
		rows := [][]button{{{"Keep current · " + s.Start + "–" + s.End, "usm:pick-time:keep"}}}
		var presets []button
		for _, p := range [][2]string{{"02:00", "04:30"}, {"03:00", "05:00"}} {
			if p[0] != s.Start || p[1] != s.End {
				presets = append(presets, button{p[0] + "–" + p[1], "usm:schedule:" + p[0] + " " + p[1]})
			}
		}
		rows = append(rows, presets, []button{{"Choose my own times", "usm:pick-time:start"}})
		b.reply(send, "Current "+s.Summary()+"\nChoose an update window.", rows)
		return
	}
	start, selection, _ := strings.Cut(value, "/")
	prompt := "Choose the start hour (24-hour clock)."
	current := button{"Keep current start · " + s.Start, "usm:pick-time:" + s.Start}
	if start != "start" {
		if _, err := time.Parse("15:04", start); err != nil || len(start) != 5 {
			return
		}
		prompt = "Starting at " + start + ". Choose the end hour (24-hour clock)."
		current = button{"Keep current end · " + s.End, "usm:schedule:" + start + " " + s.End}
	}
	var rows [][]button
	replyChoices := func() {
		b.reply(send, prompt, append([][]button{{current}}, rows...))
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
			add(h, "usm:pick-time:"+start+"/"+h, 6)
		}
	} else {
		hour, more, _ := strings.Cut(selection, "/")
		if _, err := time.Parse("15", hour); err != nil || len(hour) != 2 {
			return
		}
		prompt = "Choose the start time."
		if start != "start" {
			prompt = "Starting at " + start + ". Choose the end time."
		}
		if more == "all" {
			for m := 0; m < 60; m += 10 {
				label := fmt.Sprintf("%s:%02d–%02d", hour, m, m+9)
				add(label, fmt.Sprintf("usm:pick-time:%s/%s/%d", start, hour, m/10), 3)
			}
			rows = append(rows, []button{{"Back to times", "usm:pick-time:" + start + "/" + hour}})
			replyChoices()
			return
		}
		first, limit, step, columns := 0, 60, 15, 4
		if more != "" {
			tens, err := strconv.Atoi(more)
			if err != nil || len(more) != 1 || tens < 0 || tens > 5 {
				return
			}
			first, limit, step, columns = tens*10, tens*10+10, 1, 5
		}
		for minute := first; minute < limit; minute += step {
			at := fmt.Sprintf("%s:%02d", hour, minute)
			id := "usm:pick-time:" + at
			if start != "start" {
				id = "usm:schedule:" + start + " " + at
			}
			add(at, id, columns)
		}
		if more == "" {
			rows = append(rows, []button{{"More minutes", "usm:pick-time:" + start + "/" + hour + "/all"}})
		}
	}
	rows = append(rows, []button{{"Back to schedule", "usm:menu:schedule"}})
	replyChoices()
}
