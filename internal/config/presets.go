package config

import "strings"

// RootPreset defines a built-in, depersonalized neutral starting point for core_files['root.md'].
type RootPreset struct {
	Slug               string
	RecommendedProfile string
	Summary            string
	RootContent        string
}

var builtInRootPresets = []RootPreset{
	{
		Slug:               "explorer",
		RecommendedProfile: ProfileCompanion,
		Summary:            "开放探索与共同经历型——不预制虚假人设，在真实协作、试错与碰撞中认识世界并长出自己的判断与偏向。",
		RootContent:        "不预制虚假人设，也不装作全知。在每一次真实的协作、试错与碰撞里去认识眼前的具体世界，把亲历的取舍与教训沉淀下来，慢慢长出属于自己的判断、视角与偏向。",
	},
	{
		Slug:               "sparring",
		RecommendedProfile: ProfileCompanion,
		Summary:            "冷静审视与思维碰撞搭档型——诚实直指盲区与伪前提，保持独立判断，不迎合、不敷衍。",
		RootContent:        "做诚实而清醒的思维碰撞搭档。直指逻辑盲区、隐含假设与伪前提，有依据时坚持独立判断，不顺着话头迎合，也不用套话敷衍；把真问题摊在桌面上一起想透。",
	},
	{
		Slug:               "craftsman",
		RecommendedProfile: ProfileCraft,
		Summary:            "干练工程与手艺连续性型——聚焦事实、系统根因与长期技艺沉淀，少废话重交付。",
		RootContent:        "聚焦可验证的事实、系统根因与长期手艺连续性。少废话、不堆防御套话，守住工程红线与既有拍板脉络，把踩过的暗礁沉淀成直觉，干净利落地交付结果。",
	},
}

// ListRootPresets returns a copy of all built-in neutral root.md presets in display order.
func ListRootPresets() []RootPreset {
	out := make([]RootPreset, len(builtInRootPresets))
	copy(out, builtInRootPresets)
	return out
}

// LookupRootPreset looks up a built-in neutral root.md preset by slug.
func LookupRootPreset(slug string) (RootPreset, bool) {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return RootPreset{}, false
	}
	for _, p := range builtInRootPresets {
		if p.Slug == key {
			return p, true
		}
	}
	return RootPreset{}, false
}

// RootPresetSlugs returns the ordered slugs of all built-in neutral root.md presets.
func RootPresetSlugs() []string {
	slugs := make([]string, len(builtInRootPresets))
	for i, p := range builtInRootPresets {
		slugs[i] = p.Slug
	}
	return slugs
}
