package server

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// 被重启打断的 agent 活，自动捡回来接着跑。
//
// 老问题：进程被 SIGTERM 时，内存里的触发队列蒸发、正在跑的会话被砍在半路，
// 而「已派发」的去重标记（如 settings.kb_curator_fired_findings）通常已经落库 ——
// 结果是这条活既没做完、也不会再被派第二次，表现为「自动入库 / 验证」永久卡壳。
// 用户看到的就是会话停在一句「（运行被中断：服务正在重启…）」。
//
// 这里三件事：
//  1. resumeTriggerRuns   —— 把 trigger_runs 里 pending/running 的行重新入队，
//     running 且带会话的复用原会话续跑（transcript 已落库，模型能接着上文走）。
//  2. resumeFindingChecks —— 把上次留下的 pending/running 验证与复测接着做完，
//     而不是像老代码那样直接封成 stopped 再把活扔回给人。
//  3. resumeConversationRun —— 在已有会话上再跑一轮的公共帮手。
//
// 全部在启动收尾阶段调用，且必须放在 restoreTaskRuntimes 之后：续跑要能挂上
// 任务探索图（落库工具需要）。

// checkResumeMaxAttempts 是验证/复测自动续跑的次数上限，与触发队列同一口径。
// 没有它的话，一条「每次跑都把进程拖死」的验证会在每次启动时被反复捞起：
// 既永远得不出结论，也一直占着 idx_finding_checks_active 挡死该 finding 后续验证。
const checkResumeMaxAttempts = 3

// triggerResumeMaxAttempts 是自动续跑的次数上限。反复被重启打断的行会被放弃，
// 避免一条坏输入每次启动都烧一遍 token。
const triggerResumeMaxAttempts = 3

// resumeTriggerRuns 把上次进程没跑完的触发式专家重新排进队列。
// 非阻塞：只往队列里塞，由 pump 按原有并发 / 合并策略执行。
func (s *Server) resumeTriggerRuns() {
	if s.m == nil || s.m.pg == nil {
		return
	}
	rows, err := s.m.pg.UnfinishedTriggerRuns()
	if err != nil {
		log.Printf("[trigger-resume] 读取未完成触发失败: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	resumed, fresh, abandoned := 0, 0, 0
	// 同一会话可能挂着多条 run 行（上一次合并触发一次跑 N 条，封账前进程被砍）。
	// 这些行必须并成一次续跑：各自入队会让同一个会话被并发跑 N 遍（chatBusy 只是个
	// 布尔，拦不住），transcript 重复、token 白烧。这里按会话归并，runIDs 全带上，
	// 跑完一起封账。
	var items []triggeredRun
	byConv := map[int64]int{} // convID → items 下标
	for i := range rows {
		r := &rows[i]
		if r.Attempts >= triggerResumeMaxAttempts {
			if err := s.m.pg.AbandonTriggerRun(r.ID,
				fmt.Sprintf("连续 %d 次被中断，已放弃自动续跑", r.Attempts)); err != nil {
				log.Printf("[trigger-resume] 放弃 run %d: %v", r.ID, err)
			} else {
				// 成功也点名：否则运维只知道「放弃 1 条」，不知道是哪个 agent 的哪条活
				// 被扔了，没法补跑。
				log.Printf("[trigger-resume] 放弃 run %d（%s，已被中断 %d 次）",
					r.ID, r.AgentKey, r.Attempts)
			}
			abandoned++
			continue
		}
		if r.ConversationID != nil && *r.ConversationID > 0 {
			if idx, ok := byConv[*r.ConversationID]; ok {
				items[idx].runIDs = append(items[idx].runIDs, r.ID)
				continue
			}
			byConv[*r.ConversationID] = len(items)
			resumed++
		} else {
			fresh++
		}
		item := triggeredRun{
			agentKey:  r.AgentKey,
			title:     r.Title,
			message:   r.Message,
			taskID:    r.TaskID,
			taskDesc:  r.TaskDesc,
			taskGoal:  r.TaskGoal,
			mergeable: r.Mergeable,
			runIDs:    []int64{r.ID},
		}
		if r.ConversationID != nil && *r.ConversationID > 0 {
			item.resumeConvID = *r.ConversationID
		}
		items = append(items, item)
	}
	for _, item := range items {
		s.enqueueResumedTrigger(item)
	}
	log.Printf("[trigger-resume] 捡回 %d 条未完成触发（续跑 %d / 重排 %d，放弃 %d）",
		len(rows), resumed, fresh, abandoned)
}

// enqueueResumedTrigger 把一条恢复出来的触发直接塞进队列（不重新落库 ——
// 它已经有 trigger_runs 行了）。刻意跳过「新事件预算」：预算是给新事件用的，
// 欠下的活必须先还完，否则这条会永远停在 pending。
func (s *Server) enqueueResumedTrigger(item triggeredRun) {
	if s.ctx.Err() != nil {
		return
	}
	cfg := s.readTriggerBehavior(item.agentKey)
	s.queueMu.Lock()
	s.triggerCfg[item.agentKey] = cfg
	s.triggerQ[item.agentKey] = append(s.triggerQ[item.agentKey], item)
	s.pumpLocked(item.agentKey)
	s.queueMu.Unlock()
}

// triggerResumeMessage 是重启续跑的开场句。会话上文（含被打断的工具调用）
// 已经在 transcript 里，所以这里只交代「你被打断了、接着做完」，不重述任务。
func triggerResumeMessage(item triggeredRun) string {
	head := "【续跑】上一次触发式运行被服务重启打断，工具调用可能停在半路。\n" +
		"请接着把这件事做完：已经有结论的部分不用重做，缺什么补什么，" +
		"最后按你原本的工具约定把结果落库（该入知识库的入库、该改状态的改状态）。\n" +
		"如果上一轮其实已经做完并落库，直接回「已确认无遗留」结束。"
	if item.taskID > 0 {
		head = fmt.Sprintf("【续跑】任务 #%d 的触发式运行", item.taskID) +
			"被服务重启打断，工具调用可能停在半路。\n" +
			"请接着把这件事做完：已经有结论的部分不用重做，缺什么补什么，" +
			"最后按你原本的工具约定把结果落库。\n" +
			"如果上一轮其实已经做完并落库，直接回「已确认无遗留」结束。"
	}
	return head + "\n\n──── 原触发内容 ────\n" + item.message
}

// resumeFindingChecks 把上次进程留下的 pending/running 验证与复测重新跑起来。
//
// 和触发队列同一个病：session 一重启，验证会话被砍断，而 finding_checks /
// finding_retests 那行躺着不动。老代码直接把它标成 stopped 并提示
// 「服务重启，已中断，请重新发起」—— 等于把活扔回给人。这里改成续跑。
//
// 返回续跑条数（供日志）。
func (s *Server) resumeFindingChecks() int {
	if s.m == nil || s.m.pg == nil {
		return 0
	}
	n := 0
	// 验证（finding_checks）
	if checks, err := s.m.pg.UnfinishedFindingChecks(); err != nil {
		log.Printf("[check-resume] 读取未完成验证失败: %v", err)
	} else {
		for _, ck := range checks {
			// 先计次再判断：即使这次续跑又被打断（赶不上写回），次数也在涨。
			n2, err := s.m.pg.BumpCheckResumeAttempt(ck.ID)
			if err != nil {
				log.Printf("[check-resume] check %d 计次失败: %v", ck.ID, err)
			} else if n2 > checkResumeMaxAttempts {
				if err := s.m.pg.AbandonCheck(ck.ID, fmt.Sprintf(
					"连续 %d 次被中断，已放弃自动续跑，请查看会话后重新验证", n2-1)); err != nil {
					log.Printf("[check-resume] 放弃 check %d: %v", ck.ID, err)
				} else {
					log.Printf("[check-resume] 放弃 check %d（finding %d，已连续被打断 %d 次）",
						ck.ID, ck.FindingID, n2-1)
				}
				continue
			}
			msg := fmt.Sprintf("【续跑】上一次验证（check #%d）被服务重启中断，工具调用可能停在半路。\n"+
				"请接着把这次验证做完：已经有结论的部分不用重做，缺什么补什么，"+
				"最后用工具给出最终验证结论（verified / false_positive / inconclusive）。\n"+
				"如果上一轮其实已经得出结论并落库，直接回「已确认无遗留」结束。", ck.ID)
			if s.resumeConversationRun(ck.ConversationID, msg, fmt.Sprintf("check %d（finding %d）", ck.ID, ck.FindingID), "check-resume") {
				n++
			} else if err := s.m.pg.RollbackCheckResumeAttempt(ck.ID); err != nil {
				// 续跑没拉起来（会话忙/不存在），这次计次不算数 —— 否则几次空转
				// 就把 3 次预算耗光，这条验证一次都没真跑过却被封成 failed。
				log.Printf("[check-resume] check %d 退回续跑计数失败: %v", ck.ID, err)
			}
		}
	}
	// 复测（finding_retests）
	if retests, err := s.m.pg.UnfinishedFindingRetests(); err != nil {
		log.Printf("[check-resume] 读取未完成复测失败: %v", err)
	} else {
		for _, rt := range retests {
			n2, err := s.m.pg.BumpRetestResumeAttempt(rt.ID)
			if err != nil {
				log.Printf("[check-resume] retest %d 计次失败: %v", rt.ID, err)
			} else if n2 > checkResumeMaxAttempts {
				if err := s.m.pg.AbandonRetest(rt.ID, fmt.Sprintf(
					"连续 %d 次被中断，已放弃自动续跑，请查看会话后重新复测", n2-1)); err != nil {
					log.Printf("[check-resume] 放弃 retest %d: %v", rt.ID, err)
				} else {
					log.Printf("[check-resume] 放弃 retest %d（finding %d，已连续被打断 %d 次）",
						rt.ID, rt.FindingID, n2-1)
				}
				continue
			}
			msg := fmt.Sprintf("【续跑】上一次复测（retest #%d）被服务重启中断，工具调用可能停在半路。\n"+
				"请接着把这次复测做完：已有结论的部分不用重做，缺什么补什么，"+
				"最后用工具给出复测结论（fixed / not_fixed / inconclusive）。\n"+
				"如果上一轮其实已经得出结论并落库，直接回「已确认无遗留」结束。", rt.ID)
			if s.resumeConversationRun(rt.ConversationID, msg, fmt.Sprintf("retest %d（finding %d）", rt.ID, rt.FindingID), "check-resume") {
				n++
			} else if err := s.m.pg.RollbackRetestResumeAttempt(rt.ID); err != nil {
				log.Printf("[check-resume] retest %d 退回续跑计数失败: %v", rt.ID, err)
			}
		}
	}
	if n > 0 {
		log.Printf("[check-resume] 共续跑 %d 条未完成的验证/复测", n)
	}
	return n
}

// resumeConversationRun 在一个已有会话上再跑一轮（异步）。返回是否真的拉起了。
//
// tag 是日志前缀（check-resume / conv-resume），让运维一眼看出这条续跑是哪条
// 路径发起的 —— 三条续跑路径以前共用 "[check-resume]"，读日志时根本分不清。
//
// 续跑的那句话会作为一条 user 活动落库：模型那边它本来就在 transcript 里，
// 但界面只读活动表，不写进去用户就看不到「系统接着上文续跑了」——
// 会话会在重启后莫名其妙地自己往下走，没人知道发生了什么。
func (s *Server) resumeConversationRun(convID *int64, msg, label, tag string) bool {
	if convID == nil || *convID <= 0 {
		// 没有会话可续（理论上 CreateFindingCheck 总是连会话建的）。
		// 留着不动，交给 RecoverFindingChecks/Retests 的孤儿兜底封掉。
		return false
	}
	conv, err := s.m.pg.GetConversation(*convID)
	if err != nil || conv == nil {
		log.Printf("[%s] %s 的会话 %d 不可用: %v", tag, label, *convID, err)
		return false
	}
	busyKey := s.convBusyKey(conv.ID)
	s.chatMu.Lock()
	if s.chatBusy[busyKey] {
		s.chatMu.Unlock()
		return false
	}
	s.chatBusy[busyKey] = true
	s.chatMu.Unlock()
	if _, err := s.m.pg.AppendConvActivity(conv.ID, db.Activity{
		Worker: conv.AgentKey, Kind: "user", Summary: firstLine(msg, 200), Detail: msg,
	}); err != nil {
		log.Printf("[%s] 写续跑提示失败（会话 %d）: %v", tag, conv.ID, err)
	}
	log.Printf("[%s] 续跑 %s（会话 %d）", tag, label, conv.ID)
	go s.runConversation(conv, msg, busyKey)
	return true
}

// convResumeMaxAttempts 是普通对话轮次自动续跑的上限。和触发队列同一口径：
// 连续被打断 3 次的会话不再自动拉起（多半是每次都把进程拖死的活），
// 留给人工看一眼，而不是每次启动都再烧一遍 token。
const convResumeMaxAttempts = 3

// convResumeMessage 是「接着上文继续」的提示词。要点有三：
//  1. 明说被打断、工具调用可能停在半路 —— 否则模型会当成用户新开的话题；
//  2. 明说已确认的部分不要重做 —— 不然会把已经落库的东西再写一遍；
//  3. 用醒目的画线把原消息隔开，避免和上面这段指令混成一句。
//
// convResumeDivider 是续跑提示与原消息之间的分隔线。既给人看，也用来「拆包」：
// 连续被打断时靠它把上一次套的壳剥掉，避免【续跑】一层层套娃。
const convResumeDivider = "──── 上一轮你的输入 ────"

func convResumeMessage(orig string) string {
	return "【续跑】上一轮对话被服务重启打断（工具调用可能停在半路）。\n" +
		"请接着把这件事做完：已经确认过的结论不用重做，缺什么补什么；" +
		"如果你判断上一轮其实已经做完，直接回一句结论确认即可，不要重复执行。\n" +
		"\n──── 上一轮你的输入 ────\n" + orig
}

// userMessageText 从最后一条 user 活动里取原文。带附件的消息 Detail 是
// JSON {text, attachments}，不是纯文本 —— 直接拿去续跑会把一坨 JSON 塞给模型。
func userMessageText(detail string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return ""
	}
	// 上一轮要是本身也是一条续跑提示（连续被打断两次），取回原始输入再重新包，
	// 否则会一层层套下去：【续跑】…【续跑】…【续跑】…
	if i := strings.Index(detail, convResumeDivider); i >= 0 {
		return strings.TrimSpace(detail[i+len(convResumeDivider):])
	}
	if strings.HasPrefix(detail, "{") {
		var v struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(detail), &v); err == nil && strings.TrimSpace(v.Text) != "" {
			return v.Text
		}
	}
	return detail
}

// resumeInterruptedConversations 捡回「跑到一半进程没了」的普通对话。
//
// 这是触发式专家之外的那一大类：用户在界面上发了一条消息、或者某个 agent 的
// 会话正在跑，容器被重启/被 SIGTERM —— 会话停在半句上，之后永远没有下文。
// trigger_runs / finding_checks 那两条路径各自兜住了自己派出去的活，但普通对话
// 没有任何一张表记着「这一轮还没跑完」，于是彻底成了孤儿。用户看到的现象就是
// 「会话被直接终止，后续没有任何恢复」。
//
// 判据不是「最后一条活动是 user」（那样会漏掉已经产出过内容的轮次），
// 而是 conversations.turn_started_at 非空 —— 那个值只会在两种情况下残留：
// 正在跑（启动阶段不可能）或被砍断。
//
// 必须放在 resumeTriggerRuns / resumeFindingChecks 之后：那两条路径已经接管了
// 自己的会话，这里靠 ClaimedConversationIDs 跳过，避免同一轮跑两遍。
func (s *Server) resumeInterruptedConversations() {
	if s.m == nil || s.m.pg == nil {
		return
	}
	rows, err := s.m.pg.InterruptedConversationTurns()
	if err != nil {
		log.Printf("[conv-resume] 读取未完成会话失败: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	claimed, err := s.m.pg.ClaimedConversationIDs()
	if err != nil {
		// 拿不到就别续：宁可这一轮不捡，也不能和触发/验证续跑撞车跑两遍。
		log.Printf("[conv-resume] 读取已接管会话失败，跳过续跑: %v", err)
		return
	}
	resumed, abandoned, skipped := 0, 0, 0
	for _, r := range rows {
		if claimed[r.ConvID] {
			skipped++
			continue
		}
		msg := userMessageText(r.Msg)
		if msg == "" {
			// 连用户输入都没落库 —— 没有可续的内容。清掉标记，否则每次启动都扫到它。
			if err := s.m.pg.ClearConversationTurn(r.ConvID); err != nil {
				log.Printf("[conv-resume] 清理空会话 %d: %v", r.ConvID, err)
			}
			skipped++
			continue
		}
		if r.Attempts >= convResumeMaxAttempts {
			// 标记置空、计数留着：会话回到「闲置」状态，但不会再被自动拉起。
			if err := s.m.pg.ClearConversationTurn(r.ConvID); err != nil {
				log.Printf("[conv-resume] 放弃会话 %d: %v", r.ConvID, err)
			}
			log.Printf("[conv-resume] 放弃会话 %d（%s，已连续被打断 %d 次，不再自动续跑）",
				r.ConvID, r.AgentKey, r.Attempts)
			abandoned++
			continue
		}
		// 先记一次再拉起：万一这次又被砍断（defer 来不及跑），次数也在涨。
		if err := s.m.pg.BumpConversationTurnAttempt(r.ConvID); err != nil {
			log.Printf("[conv-resume] 会话 %d 计次失败: %v", r.ConvID, err)
		}
		if s.resumeConversationRun(&r.ConvID, convResumeMessage(msg),
			fmt.Sprintf("会话 %d（%s）", r.ConvID, r.AgentKey), "conv-resume") {
			resumed++
		} else if err := s.m.pg.RollbackConversationTurnAttempt(r.ConvID); err != nil {
			// 同上：没拉起来就不该占一次续跑预算。
			log.Printf("[conv-resume] 会话 %d 退回续跑计数失败: %v", r.ConvID, err)
		}
	}
	if resumed > 0 || abandoned > 0 {
		log.Printf("[conv-resume] 捡回 %d 条被中断的对话（放弃 %d 条，跳过 %d 条）",
			resumed, abandoned, skipped)
	}
}
