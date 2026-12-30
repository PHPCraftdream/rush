package sessionprompt

import "github.com/PHPCraftdream/rush/internal/store/message"

// DeferUserMessagesPastToolRound moves injected users after matching tool
// results. A web or CLI inject is persisted while a tool runs, but its
// created_at can sort before the tool result; strict providers reject that
// interruption (#1066).
func DeferUserMessagesPastToolRound(msgs []message.Message) []message.Message {
	out := make([]message.Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		out = append(out, m)
		if m.Role != message.Assistant {
			continue
		}
		need := make(map[string]struct{})
		for _, tc := range m.ToolCalls() {
			need[tc.ID] = struct{}{}
		}
		if len(need) == 0 {
			continue
		}

		end := -1
		userSeen, userBeforeLaterResult := false, false
	scan:
		for j := i + 1; j < len(msgs); j++ {
			switch msgs[j].Role {
			case message.Tool:
				for _, tr := range msgs[j].ToolResults() {
					if _, needed := need[tr.ToolCallID]; !needed {
						continue
					}
					if userSeen {
						userBeforeLaterResult = true
					}
					delete(need, tr.ToolCallID)
					end = j
				}
				if len(need) == 0 {
					break scan
				}
			case message.User:
				userSeen = true
			default:
				break scan // another assistant step ends this round
			}
		}
		if end < 0 || !userBeforeLaterResult {
			continue
		}

		var tools, users []message.Message
		for j := i + 1; j <= end; j++ {
			switch msgs[j].Role {
			case message.Tool:
				tools = append(tools, msgs[j])
			case message.User:
				users = append(users, msgs[j])
			}
		}
		out = append(out, tools...)
		out = append(out, users...)
		i = end
	}
	return out
}
