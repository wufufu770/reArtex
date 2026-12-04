package renderpipeline

// 标注入库管线（0.15.183 F-08）：resolve → render → store → db 一条道。
// 任何一步失败都整体失败——不出「没画框的图」「没登记的文件」这类半成品。

import (
	"context"
	"fmt"

	"github.com/Autumn-27/artex/annotate"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderstore"
)

// Pipeline 组装出图管线。R 渲染出 PNG 字节，Store 落盘字节，DB 登记索引。
type Pipeline struct {
	R     Renderer
	Store *renderstore.Store
	DB    *db.DB
}

// Outcome 是一次标注入库的结果：图索引 + 每条标注的命中明细（hits=0 的未
// 命中条目原样返回，调用方自行决定是否换选择器重出）。
type Outcome struct {
	ImageID     int64    `json:"image_id"`
	Hash        string   `json:"hash"`
	Width       int      `json:"width"`
	Height      int      `json:"height"`
	TotalHits   int      `json:"total_hits"`
	Annotations []OutcomeItem `json:"annotations"`
}

// OutcomeItem 是单条标注的解析结果。
type OutcomeItem struct {
	Index  int              `json:"index"`
	Hits   int              `json:"hits"`
	Ranges []annotate.Range `json:"ranges"`
	Err    string           `json:"err,omitempty"` // 结构性错（参数错）：该条未参与出图
}

// AnnotateAndStore 把 annotations 应用到 message 上出一张标注图并入库：
// kind=annotation，来源快照与摘要随行记录（DOCX 图题用）。
func (p *Pipeline) AnnotateAndStore(ctx context.Context, findingID int64,
	side annotate.Side, message string, anns []annotate.Annotation, summary string,
	snapshotID string) (*Outcome, error) {

	if p == nil || p.R == nil || p.Store == nil || p.DB == nil {
		return nil, fmt.Errorf("渲染管线未装配（R/Store/DB 缺一不可）")
	}
	if len(anns) == 0 {
		return nil, fmt.Errorf("至少要有一条标注")
	}
	if len(anns) > annotate.MaxAnnotations {
		return nil, fmt.Errorf("标注过多：%d 条，上限 %d", len(anns), annotate.MaxAnnotations)
	}
	// 先全部解析：结构性错在这里整体拒绝（参数错，不浪费一次真实渲染）。
	ranges := make([]annotate.Range, 0, len(anns))
	items := make([]OutcomeItem, len(anns))
	for i, a := range anns {
		res, err := annotate.Resolve(message, a)
		items[i].Index = i
		if err != nil {
			items[i].Err = err.Error()
			continue
		}
		items[i].Hits = res.Hits
		items[i].Ranges = res.Ranges
		ranges = append(ranges, res.Ranges...)
	}
	if len(ranges) == 0 {
		// 全部条目要么参数错要么未命中——没有可画的东西，出图没有意义。
		for _, it := range items {
			if it.Err != "" {
				return nil, fmt.Errorf("第 %d 条标注不可用：%s", it.Index+1, it.Err)
			}
		}
		return nil, fmt.Errorf("全部标注均未命中报文，无内容可框")
	}
	png, err := p.R.Render(ctx, Input{Side: side, Content: message, Ranges: ranges})
	if err != nil {
		return nil, err
	}
	hash, err := p.Store.Save(png)
	if err != nil {
		return nil, err
	}
	w, h, err := renderstore.PNGDimensions(png)
	if err != nil {
		return nil, err // 渲染器返回过坏图：显式失败，不登记
	}
	id, err := p.DB.InsertRenderImage(db.InsertRenderImageInput{
		FindingID:  findingID,
		Kind:       db.RenderImageAnnotation,
		Side:       string(side),
		SnapshotID: snapshotID,
		Summary:    summary,
		Hash:       hash,
		Width:      w,
		Height:     h,
		Size:       int64(len(png)),
	})
	if err != nil {
		return nil, err
	}
	total := 0
	for _, it := range items {
		total += it.Hits
	}
	return &Outcome{ImageID: id, Hash: hash, Width: w, Height: h,
		TotalHits: total, Annotations: items}, nil
}
