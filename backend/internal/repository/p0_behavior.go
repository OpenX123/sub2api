package repository

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"time"
)

var _ service.P0Store = (*contentModerationHashCache)(nil)

func (c *contentModerationHashCache) P0Secret(ctx context.Context) ([]byte, error) {
	if secret := c.p0Key.Load(); secret != nil {
		if key, ok := secret.([]byte); ok {
			return key, nil
		}
	}
	const key = "risk:p0:v1:secret"
	secret, err := c.rdb.Get(ctx, key).Bytes()
	if err == redis.Nil {
		b := make([]byte, 32)
		if _, err = rand.Read(b); err != nil {
			return nil, err
		}
		if err = c.rdb.SetNX(ctx, key, b, 0).Err(); err != nil {
			return nil, err
		}
		secret, err = c.rdb.Get(ctx, key).Bytes()
	}
	if err == nil {
		c.p0Key.Store(secret)
	}
	return secret, err
}

func p0Base(uid int64) string { return fmt.Sprintf("risk:p0:v1:{%d}:", uid) }

// Fixed UTC buckets. Only admit bounded numbers of template and task fields.
// All keys for a user share a Redis hash slot. No input text is stored.
var observeP0 = redis.NewScript(`
local now=tonumber(redis.call('TIME')[1])
local prefix=KEYS[1]
local stream=prefix..ARGV[1]..':'
local streams=prefix..'streams:'..math.floor(now/86400)
if redis.call('HLEN',streams)>=256 and redis.call('HEXISTS',streams,ARGV[1])==0 then return {} end
if redis.call('HSETNX',streams,ARGV[1],1)==1 then redis.call('EXPIRE',streams,86400) end
local keys={}
local result={}
local function get(k,f) return tonumber(redis.call('HGET',k,f) or '0') end
local function inc(k,f) return redis.call('HINCRBY',k,f,1) end
for i,d in ipairs({60,300,1800,3600,86400,604800}) do
 local key=stream..d..':'..math.floor(now/d)
 keys[i]=key
 result[i]=inc(key,'n')
 if result[i]==1 then redis.call('EXPIRE',key,d==86400 and 691200 or d+60) end
end
local template='t:'..ARGV[2]
local repeats=0
if ARGV[2]~='' and (redis.call('HLEN',keys[2])<512 or redis.call('HEXISTS',keys[2],template)==1) then repeats=inc(keys[2],template) end
local distinct=0
if repeats>0 and ARGV[7]~='' then
 local field='d:'..ARGV[2]
 if get(keys[2],field)<10 and redis.call('HLEN',keys[2])<512 and redis.call('HSETNX',keys[2],'i:'..ARGV[7],1)==1 then inc(keys[2],field) end
 distinct=get(keys[2],field)
end
local stage=ARGV[3]
if stage~='' then inc(keys[3],stage) end
local linked,models=0,0
if ARGV[4]~='' and stage~='' then
 local task=prefix..'task:'..ARGV[4]
 redis.call('HSETNX',task,stage,1)
 if get(task,'models')<16 and redis.call('HSETNX',task,'model:'..ARGV[5],1)==1 then inc(task,'models') end
 if redis.call('TTL',task)<0 then redis.call('EXPIRE',task,1800) end
 linked=get(task,'author')+get(task,'answer')+get(task,'review')
 models=get(task,'models')
end
if redis.call('HSETNX',keys[5],'h:'..math.floor(now/3600),1)==1 then inc(keys[5],'hours') end
local previous,days=0,0
for offset=1,7 do
 local n=get(stream..'86400:'..(math.floor(now/86400)-offset),'n')
 if n>0 then previous=previous+n; days=days+1 end
end
previous=math.floor(previous/math.max(days,1))
local cooldown=0
if ARGV[6]~='' then cooldown=math.max(0,redis.call('TTL',prefix..'cool:'..ARGV[6])) end
for _,v in ipairs({repeats,get(keys[3],'author'),get(keys[3],'answer'),get(keys[3],'review'),models,get(keys[5],'hours'),previous,get(keys[3],'eligible'),get(keys[3],'zero'),get(keys[4],'long'),get(keys[4],'completed'),get(keys[4],'output'),linked,cooldown,distinct}) do table.insert(result,v) end
return result
`)

func (c *contentModerationHashCache) P0Observe(ctx context.Context, s service.P0Sample) (service.P0Stats, error) {
	var r service.P0Stats
	v, err := observeP0.Run(ctx, c.rdb, []string{p0Base(s.UserID)}, s.Stream, s.Template, s.Stage, s.Task, s.Model, s.Body, s.Input).Int64Slice()
	if err != nil {
		return r, err
	}
	if len(v) != 21 {
		return r, fmt.Errorf("invalid P0 counters: %d", len(v))
	}
	r.Distinct = v[20]
	copy(r.Counts[:], v[:6])
	r.Repeats, r.Authors, r.Answers, r.Reviews, r.Models = v[6], v[7], v[8], v[9], v[10]
	r.ActiveHours, r.PreviousDaily, r.Eligible, r.Zero = v[11], v[12], v[13], v[14]
	r.Long, r.Completed, r.Output, r.Linked, r.Cooldown = v[15], v[16], v[17], v[18], v[19]
	return r, nil
}

// Only use zero-cache counts after the stream has demonstrated real cache
// support. Short inputs and streams with no cache telemetry are excluded.
var finishP0 = redis.NewScript(`
local now=tonumber(redis.call('TIME')[1])
local k=KEYS[1]..'1800:'..math.floor(now/1800)
local h=KEYS[1]..'3600:'..math.floor(now/3600)
local input,cached,output=tonumber(ARGV[1]),tonumber(ARGV[2]),tonumber(ARGV[3])
if cached>0 then redis.call('SET',KEYS[1]..'supported',1,'EX',86400) end
if input+cached>=4096 and redis.call('EXISTS',KEYS[1]..'supported')==1 then
 redis.call('HINCRBY',k,'eligible',1)
 if cached==0 then redis.call('HINCRBY',k,'zero',1) end
 redis.call('EXPIRE',k,3660)
end
redis.call('HINCRBY',h,'completed',1)
redis.call('HINCRBY',h,'output',output)
if output>=2048 then redis.call('HINCRBY',h,'long',1) end
redis.call('EXPIRE',h,7260)
return 1
`)

func (c *contentModerationHashCache) P0Finish(ctx context.Context, s service.P0Sample, input, read, write, output int) error {
	return finishP0.Run(ctx, c.rdb, []string{p0Base(s.UserID) + s.Stream + ":"}, input, read+write, output).Err()
}

var retryP0 = redis.NewScript(`
if redis.call('EXISTS',KEYS[2])==1 then return 0 end
local n=redis.call('INCR',KEYS[1])
if n==1 then redis.call('EXPIRE',KEYS[1],60) end
if n>=60 then redis.call('SET',KEYS[2],1,'EX',60);redis.call('DEL',KEYS[1]) end
return n
`)

func (c *contentModerationHashCache) P0Retry(ctx context.Context, s service.P0Sample) error {
	base := p0Base(s.UserID)
	return retryP0.Run(ctx, c.rdb, []string{base + "retry:" + s.Body, base + "cool:" + s.Body}).Err()
}

func (c *contentModerationHashCache) P0Save(ctx context.Context, e service.P0Event, s service.P0Sample, notify bool) (bool, error) {
	b, err := json.Marshal(e)
	if err != nil {
		return false, err
	}
	base := p0Base(e.UserID)
	key := base + "events"
	pipe := c.rdb.Pipeline()
	pipe.LPush(ctx, key, b)
	pipe.LTrim(ctx, key, 0, 99)
	pipe.Expire(ctx, key, 7*24*time.Hour)
	var notice *redis.BoolCmd
	if notify {
		notice = pipe.SetNX(ctx, base+"notice:"+e.Level+":"+e.Reason, 1, 15*time.Minute)
	}
	_, err = pipe.Exec(ctx)
	return err == nil && notice != nil && notice.Val(), err
}
func (c *contentModerationHashCache) P0History(ctx context.Context, id int64) ([]service.P0Event, error) {
	rows, err := c.rdb.LRange(ctx, p0Base(id)+"events", 0, 99).Result()
	if err != nil {
		return nil, err
	}
	events := make([]service.P0Event, 0, len(rows))
	for _, row := range rows {
		var e service.P0Event
		if json.Unmarshal([]byte(row), &e) == nil && e.UserID == id {
			events = append(events, e)
		}
	}
	return events, nil
}
