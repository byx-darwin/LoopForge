package gitwork

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"agentflow/internal/domain"
)

// SyncDefaultCheckout only updates the registered checkout when it is on the
// same branch and has no local changes or commits outside the remote branch.
func SyncDefaultCheckout(ctx context.Context, dir, remote, branch, landed string) error {
	if !filepath.IsAbs(dir) || !domain.ValidNewWorkBranchName(branch) ||
		(len(landed) != 40 && len(landed) != 64) || strings.Trim(landed, "0123456789abcdef") != "" {
		return errors.New("本地同步需要绝对路径和有效的默认分支")
	}
	if prefix, err := C(ctx, dir, "rev-parse", "--show-prefix"); err != nil || prefix != "" {
		return errors.New("本地路径不是 Git 工作区根目录")
	}
	origin, err := C(ctx, dir, "config", "--local", "--get", "remote.origin.url")
	actual, actualOK := domain.ParseRepositoryURL(origin)
	expected, expectedOK := domain.ParseRepositoryURL(remote)
	if err != nil || (origin != remote && !(actualOK && expectedOK && actual.Project == expected.Project)) {
		return errors.New("本地 origin 与交付仓库不一致")
	}
	ref := "refs/heads/" + branch
	tracking := "refs/remotes/origin/" + branch
	if current, err := C(ctx, dir, "symbolic-ref", "-q", "HEAD"); err != nil || current != ref {
		return errors.New("本地工作区须先检出默认分支")
	}
	if dirty, err := C(ctx, dir, "status", "--porcelain", "--untracked-files=all"); err != nil || dirty != "" {
		return errors.New("本地工作区有未提交的改动")
	}
	if _, err := C(ctx, dir, "fetch", "--no-tags", "--", remote, ref+":"+tracking); err != nil {
		return errors.New("无法拉取本地工作区的默认分支")
	}
	if _, err := C(ctx, dir, "merge-base", "--is-ancestor", landed, tracking); err != nil {
		return errors.New("本地远端跟踪分支没有包含已核验的合并提交")
	}
	if _, err := C(ctx, dir, "merge-base", "--is-ancestor", "HEAD", tracking); err != nil {
		return errors.New("本地默认分支有独立提交，无法快进")
	}
	if _, err := C(ctx, dir, "-c", "core.hooksPath=/dev/null", "merge", "--ff-only", "--no-overwrite-ignore", tracking); err != nil {
		return errors.New("本地默认分支无法快进")
	}
	_, err = C(ctx, dir, "symbolic-ref", "refs/remotes/origin/HEAD", tracking)
	if err != nil {
		return errors.New("无法更新本地远端默认分支指向")
	}
	return nil
}
