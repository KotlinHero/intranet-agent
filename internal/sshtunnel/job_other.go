//go:build !windows

package sshtunnel

// assignToJob 在类 Unix 上不需要（进程组/父进程退出行为由调用方处理）。
func assignToJob(int) {}
