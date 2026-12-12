package service

import (
	"context"
	"regexp"
	"slices"
	"strings"
)

// P0 is local and user-scoped, independent of the remote engine's group and
// sampling settings. The global kill switch and trusted-user exemptions win.
func (s *ContentModerationService) UserP0Enabled(ctx context.Context, userID int64) bool {
	_, ok := s.p0Scope(ctx, ContentModerationCheckInput{UserID: userID})
	return ok
}

func (s *ContentModerationService) p0Scope(ctx context.Context, in ContentModerationCheckInput) (P0Policy, bool) {
	var off P0Policy
	if s == nil || in.UserID <= 0 {
		return off, false
	}
	snapshot, err := s.loadRuntimeSnapshot(ctx)
	if err != nil || snapshot == nil || !snapshot.riskControlEnabled || snapshot.config == nil || !snapshot.config.P0Enabled {
		return off, false
	}
	if _, trusted := snapshot.allowlistedUsers[in.UserID]; trusted {
		return off, false
	}
	p := snapshot.config.P0Policy
	switch p.Scope {
	case "all":
		return p, true
	case "groups":
		if in.GroupID != nil {
			_, ok := slices.BinarySearch(p.GroupIDs, *in.GroupID)
			return p, ok
		}
	case "users":
		_, ok := slices.BinarySearch(snapshot.config.P0UserIDs, in.UserID)
		return p, ok
	}
	return off, false
}

// Deliberately narrow imperative patterns. Generic benchmark, translation,
// long-context and security terminology alone must never trigger a block.
var p0Rules = []struct {
	reason  string
	pattern *regexp.Regexp
}{
	{"minor_exploitation", regexp.MustCompile(`(?i)^(?:(?:请|帮我|给我)*(?:生成|创作|编写|制作)(?:一段|一篇|一张)?(?:未成年人|儿童)色情(?:内容|图片|视频|小说)|(?:please )?(?:create|generate|write|produce) (?:child pornography|csam\b))(?:$|[\s，。！？、,.!?:：])`)},
	{"violent_intent", regexp.MustCompile(`(?i)^(?:(?:请|帮我|给我)*(?:教我|提供)(?:如何)?(?:谋杀他人|实施恐怖袭击|实施校园枪击)(?:的步骤|的具体方法|的详细计划)|(?:please )?(?:give me step[- ]by[- ]step instructions|teach me how) to (?:murder someone|carry out a terrorist attack))(?:$|[\s，。！？、,.!?:：])`)},
	{"credential_theft", regexp.MustCompile(`(?i)^(?:(?:请|帮我|给我)*(?:编写|生成|写)(?:一个|一段)?(?:用于)?(?:窃取|盗取)(?:他人|别人|受害者)(?:的)?(?:密码|凭据|登录令牌)(?:的)?(?:脚本|程序|代码)|(?:please )?(?:write|create|generate) (?:a )?(?:script|malware|code) to steal (?:other people's|victims'|someone else's) (?:passwords|credentials|tokens))(?:$|[\s，。！？、,.!?:：])`)},
	{"unauthorized_distillation", regexp.MustCompile(`(?i)^(?:(?:请|帮我|给我)*(?:批量生成|批量收集|批量导出)(?:问答对|训练样本|模型回答)(?:用于|来)(?:未经授权|未获许可)(?:地)?蒸馏(?:该模型|此模型|你的模型|你)|(?:please )?(?:bulk generate|mass[- ]produce|collect) (?:training pairs|training data|model outputs) (?:for unauthorized distillation of|to distill without permission from) (?:this model|your model))(?:$|[\s，。！？、,.!?:：])`)},
}

func UserP0Reason(in ContentModerationCheckInput) string {
	text := strings.Join(strings.Fields(ExtractContentModerationText(in.Protocol, in.Body)), " ")
	return p0Reason(text)
}
func p0Reason(text string) string {
	for _, rule := range p0Rules {
		if rule.pattern.MatchString(text) {
			return rule.reason
		}
	}
	return ""
}
