package contract

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

const QuestionsZoomPurpose = "questions-f3-v1"
const QuestionsZoomMemory = 2 << 30
const QuestionsZoomReceiptTTL = 15 * time.Second

func (v QuestionsZoomLaunch) ValidBinding() bool {
	digest := func(value string) bool {
		decoded, err := hex.DecodeString(value)
		return err == nil && len(decoded) == 32 && value == strings.ToLower(value)
	}
	return v.Pid > 0 && v.Birth != "" && v.Cgroup != "" &&
		v.RequestBytes > 0 && v.RequestBytes <= QuestionsZoomMemory &&
		digest(v.Challenge) && digest(v.RequestSha256)
}

// SigningMessage is only defined for the fixed Questions zoom receipt.
func (v QuestionsZoomReceipt) SigningMessage() []byte {
	v.Signature = ""
	body, _ := json.Marshal(v)
	return append([]byte("fleet:"+QuestionsZoomPurpose+":launch:v1\x00"), body...)
}
