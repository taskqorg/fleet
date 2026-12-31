package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/phaseadmission"
	"golang.org/x/sys/unix"
)

const questionsZoomGate = 1

// The signed release builder sets only the public verifier via -ldflags.
var questionsZoomPublicKeyHex string

func confirmQuestionsZoom(ctx context.Context, client heavyCommandClient, journalPath string, ticket phaseadmission.Ticket, execution string, launch contract.QuestionsZoomLaunch) (*contract.QuestionsZoomReceipt, error) {
	if !launch.ValidBinding() || execution == "" {
		return nil, errors.New("invalid Questions zoom launch")
	}
	ctx, cancel := context.WithTimeout(ctx, probeWait)
	defer cancel()
	record, err := commitZoomUnit(ctx, journalPath, ticket, int(launch.Pid), &launch)
	if err != nil {
		return nil, err
	}
	binding := contract.HeavyCommandTicket{RequestId: ticket.ID, Generation: int64(ticket.Generation), Round: int64(ticket.Round)}
	reply, err := client.exchange(ctx, contract.HeavyCommandRequest{
		Action: "confirm-questions-zoom", Ticket: &binding, ExecutionId: &execution, QuestionsZoomLaunch: &launch,
	})
	if err != nil {
		return nil, err
	}
	if receipt := reply.QuestionsZoomReceipt; receipt == nil || receipt.Ticket != binding ||
		receipt.Host != client.host || receipt.Execution != execution || receipt.Launch != launch {
		return nil, errors.New("Questions zoom receipt binding differs")
	}
	db, err := openHeavyCommandJournal(journalPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var count int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM heavy_command_reservation
		WHERE request_id=? AND generation=? AND round=? AND closing_at IS NULL AND state='start-intent'
		AND scope=? AND pid=? AND process_identity=?`,
		ticket.ID, ticket.Generation, ticket.Round, record.Scope, record.PID, record.Identity).Scan(&count)
	if err != nil || count != 1 || ctx.Err() != nil {
		return nil, errors.New("Questions zoom launch fenced")
	}
	return reply.QuestionsZoomReceipt, nil
}

func runQuestionsZoomTransport(ctx context.Context, socket string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reply, owner, err := askHeavyLocal(ctx, contract.QuestionsZoomPurpose)
	if err != nil {
		return err
	}
	defer owner.Close()
	stop := context.AfterFunc(ctx, func() { _ = os.Stdin.Close(); _ = owner.Close() })
	defer stop()
	if reply.Ticket == nil {
		return errors.New("Questions zoom requires a chrome-zoom ticket")
	}
	if _, err := fmt.Fprintln(os.Stdout, "admission-ready"); err != nil {
		return err
	}
	input := bufio.NewReader(os.Stdin)
	request, err := input.ReadBytes('\n')
	if err != nil || ctx.Err() != nil {
		return errors.New("Questions zoom request unavailable")
	}
	errtrack.Go("browser.questions-zoom.peer", func() {
		// This protocol carries one request. EOF or a second packet closes the lease.
		_, _ = input.ReadByte()
		cancel()
	})
	backend, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer backend.Close()
	stopBackend := context.AfterFunc(ctx, func() { _ = backend.Close() })
	defer stopBackend()
	_ = backend.SetDeadline(time.Now().Add(2 * probeWait))
	if _, err := backend.Write([]byte{questionsZoomGate}); err != nil {
		return err
	}
	var launch contract.QuestionsZoomLaunch
	if err := json.NewDecoder(io.LimitReader(backend, 4096)).Decode(&launch); err != nil {
		return errors.New("Questions zoom challenge unavailable")
	}
	launch.RequestSha256, launch.RequestBytes = sha(request), int64(len(request))
	if err := json.NewEncoder(owner).Encode(launch); err != nil {
		return err
	}
	_ = owner.SetReadDeadline(time.Now().Add(2 * probeWait))
	var receipt contract.QuestionsZoomReceipt
	if err := json.NewDecoder(io.LimitReader(owner, 4096)).Decode(&receipt); err != nil || receipt.Signature == "" {
		return errors.New("Questions zoom launch refused")
	}
	_ = owner.SetReadDeadline(time.Time{})
	lease, endLease := observeHeavyOwner(ctx, owner, reply.Ticket)
	defer endLease()
	cut := context.AfterFunc(lease, func() { _ = backend.Close() })
	defer cut()
	if err := lease.Err(); err != nil {
		return err
	}
	if err := json.NewEncoder(backend).Encode(receipt); err != nil {
		return err
	}
	if _, err := backend.Write(request); err != nil {
		return err
	}
	_ = backend.SetDeadline(time.Time{})
	_, err = io.Copy(os.Stdout, backend)
	return err
}

func questionsZoomRequest(input *os.File, output io.Writer) ([]byte, error) {
	var marker [1]byte
	for {
		_, _, err := unix.Recvfrom(int(input.Fd()), marker[:], unix.MSG_PEEK)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if marker[0] != questionsZoomGate {
		return nil, nil
	}
	if _, err := io.ReadFull(input, marker[:]); err != nil {
		return nil, err
	}
	key, err := readQuestionsZoomVerifier()
	if err != nil {
		return nil, err
	}
	pid := os.Getpid()
	birth, err := processIdentity(pid)
	if err != nil {
		return nil, err
	}
	cgroup, err := os.ReadFile("/proc/self/cgroup")
	scope, ok := strings.CutPrefix(strings.TrimSpace(string(cgroup)), "0::")
	scope = "/sys/fs/cgroup" + scope
	if err != nil || !ok || !zoomCgroup.MatchString(scope) {
		return nil, errors.New("Questions zoom unit scope unavailable")
	}
	var challenge [32]byte
	if _, err := rand.Read(challenge[:]); err != nil {
		return nil, err
	}
	local := contract.QuestionsZoomLaunch{Pid: int64(pid), Birth: birth, Cgroup: scope, Challenge: hex.EncodeToString(challenge[:])}
	challengeDeadline := time.Now().Add(contract.QuestionsZoomReceiptTTL)
	if err := json.NewEncoder(output).Encode(local); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(input)
	line, err := reader.ReadSlice('\n')
	var receipt contract.QuestionsZoomReceipt
	if err != nil || json.Unmarshal(line, &receipt) != nil ||
		!validQuestionsZoomReceipt(receipt, local, key, time.Now(), challengeDeadline) {
		return nil, errors.New("Questions zoom receipt rejected")
	}
	request, err := io.ReadAll(io.LimitReader(reader, receipt.Launch.RequestBytes))
	var mode struct{ Profile string }
	if err != nil || int64(len(request)) != receipt.Launch.RequestBytes || sha(request) != receipt.Launch.RequestSha256 ||
		len(request) == 0 || request[len(request)-1] != '\n' ||
		json.Unmarshal(request, &mode) != nil || mode.Profile != contract.QuestionsZoomPurpose ||
		!freshQuestionsZoomReceipt(receipt, time.Now(), challengeDeadline) {
		return nil, errors.New("Questions zoom request differs from receipt")
	}
	return request, nil
}

func freshQuestionsZoomReceipt(receipt contract.QuestionsZoomReceipt, now, challengeDeadline time.Time) bool {
	return now.Before(challengeDeadline) && now.UnixMilli() < receipt.ExpiresAt
}

func validQuestionsZoomReceipt(receipt contract.QuestionsZoomReceipt, local contract.QuestionsZoomLaunch, key ed25519.PublicKey, now, challengeDeadline time.Time) bool {
	launch := receipt.Launch
	if !launch.ValidBinding() {
		return false
	}
	local.RequestSha256, local.RequestBytes = launch.RequestSha256, launch.RequestBytes
	signature, err := hex.DecodeString(receipt.Signature)
	return err == nil && launch == local && receipt.Host != "" && receipt.Execution != "" &&
		receipt.Ticket.RequestId != "" && receipt.Ticket.Generation > 0 && receipt.Ticket.Round > 0 &&
		freshQuestionsZoomReceipt(receipt, now, challengeDeadline) &&
		ed25519.Verify(key, receipt.SigningMessage(), signature)
}

func readQuestionsZoomVerifier() (ed25519.PublicKey, error) {
	unavailable := errors.New("Questions zoom verifier unavailable")
	key, err := hex.DecodeString(questionsZoomPublicKeyHex)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, unavailable
	}
	return key, nil
}
