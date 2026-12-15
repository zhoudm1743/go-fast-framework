package driverkit

import (
	"encoding/json"
	"fmt"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

// Payload 持久化队列驱动的统一序列化任务载荷（与 redis_driver 线格式保持一致）。
type Payload struct {
	Signatures []string          `json:"signatures"`
	Jobs       []json.RawMessage `json:"jobs"`
	Queue      string            `json:"queue"`
	Retry      int               `json:"retry"`
	Attempts   int               `json:"attempts"`
	CreatedAt  int64             `json:"created_at"`
}

type payloadJob struct {
	Signature string               `json:"signature"`
	Args      []contracts.QueueArg `json:"args"`
}

// MarshalJob 将任务签名与参数序列化为 JSON。
func MarshalJob(job contracts.QueueJob, args []contracts.QueueArg) (json.RawMessage, error) {
	data, err := json.Marshal(payloadJob{Signature: job.Signature(), Args: args})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// MarshalJobs 批量序列化任务链，返回签名列表与 JSON 载荷列表。
func MarshalJobs(jobs []contracts.QueueChain) ([]string, []json.RawMessage, error) {
	sigs := make([]string, 0, len(jobs))
	raws := make([]json.RawMessage, 0, len(jobs))
	for _, item := range jobs {
		raw, err := MarshalJob(item.Job, item.Args)
		if err != nil {
			return nil, nil, err
		}
		sigs = append(sigs, item.Job.Signature())
		raws = append(raws, raw)
	}
	return sigs, raws, nil
}

// ResolvedJob 反序列化后的可执行任务。
type ResolvedJob struct {
	signature string
	args      []contracts.QueueArg
}

// ResolveJob 从 JSON 载荷解析任务签名与参数。
func ResolveJob(raw json.RawMessage) (*ResolvedJob, error) {
	var pj payloadJob
	if err := json.Unmarshal(raw, &pj); err != nil {
		return nil, fmt.Errorf("解析任务失败: %w", err)
	}
	return &ResolvedJob{signature: pj.Signature, args: pj.Args}, nil
}

// Handle 按签名从注册表重建任务并执行；driver 用于错误前缀（如 redis / kafka / rabbitmq）。
func (r *ResolvedJob) Handle(driver string) error {
	job := GetJob(r.signature)
	if job == nil {
		return fmt.Errorf("[GoFast] %s queue: 未注册的任务类型 %q", driver, r.signature)
	}
	anyArgs := make([]any, len(r.args))
	for i, a := range r.args {
		anyArgs[i] = a.Value
	}
	return job.Handle(anyArgs...)
}

// ResolveChains 从持久化载荷按签名重建完整任务链。
func ResolveChains(p Payload) ([]contracts.QueueChain, error) {
	chains := make([]contracts.QueueChain, 0, len(p.Jobs))
	for _, raw := range p.Jobs {
		rj, err := ResolveJob(raw)
		if err != nil {
			return nil, err
		}
		job := GetJob(rj.signature)
		if job == nil {
			return nil, fmt.Errorf("[GoFast] queue: 未注册的任务类型 %q", rj.signature)
		}
		chains = append(chains, contracts.QueueChain{Job: job, Args: rj.args})
	}
	return chains, nil
}

// ExecChain 同步按顺序执行任务链；任一失败即终止。
func ExecChain(chain []contracts.QueueChain, driver string) error {
	for _, item := range chain {
		args := make([]any, len(item.Args))
		for i, a := range item.Args {
			args[i] = a.Value
		}
		if err := item.Job.Handle(args...); err != nil {
			return fmt.Errorf("[GoFast] %s queue job %s failed: %w", driver, item.Job.Signature(), err)
		}
	}
	return nil
}
