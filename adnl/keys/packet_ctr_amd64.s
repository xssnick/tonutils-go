// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by the BSD-style license in LICENSE-Go.
//
// Adapted from Go 1.26 crypto/internal/fips140/aes/{aes,ctr}_amd64.s.
// Only AES-256 encryption is needed for a packet. Expand its key once
// in a local frame, then process eight counter blocks in parallel.

//go:build !purego && !race && !asan && !msan && !boringcrypto

#include "textflag.h"

DATA bswapMask<>+0(SB)/8, $0x08090a0b0c0d0e0f
DATA bswapMask<>+8(SB)/8, $0x0001020304050607
GLOBL bswapMask<>(SB), RODATA|NOPTR, $16

// X0 and X2 hold the last even and odd round keys. X4 starts at zero.
#define EXPAND(rc, shuffle, prev, key, offset) \
	AESKEYGENASSIST $rc, prev, X1; \
	PSHUFD $shuffle, X1, X1; \
	SHUFPS $0x10, key, X4; \
	PXOR X4, key; \
	SHUFPS $0x8c, key, X4; \
	PXOR X4, key; \
	PXOR X1, key; \
	MOVOU key, offset(SP)

// DI:SI is the full counter, including the carry out of the low limb.
#define COUNTER(reg) \
	MOVQ SI, reg; \
	PINSRQ $1, DI, reg; \
	PSHUFB X9, reg; \
	ADDQ $1, SI; \
	ADCQ $0, DI

#define ROUND(op, offset) \
	MOVOU offset(SP), X0; \
	op X0, X1; \
	op X0, X2; \
	op X0, X3; \
	op X0, X4; \
	op X0, X5; \
	op X0, X6; \
	op X0, X7; \
	op X0, X8

// func packetKeystream(stream *[1536]byte, kiv *[48]byte, groups int)
TEXT ·packetKeystream(SB), NOSPLIT, $240-24
	MOVQ stream+0(FP), DX
	MOVQ kiv+8(FP), AX
	MOVQ groups+16(FP), CX

	MOVOU (AX), X0
	MOVOU 16(AX), X2
	MOVOU X0, 0(SP)
	MOVOU X2, 16(SP)
	PXOR X4, X4
	EXPAND(0x01, 0xff, X2, X0, 32)
	EXPAND(0x01, 0xaa, X0, X2, 48)
	EXPAND(0x02, 0xff, X2, X0, 64)
	EXPAND(0x02, 0xaa, X0, X2, 80)
	EXPAND(0x04, 0xff, X2, X0, 96)
	EXPAND(0x04, 0xaa, X0, X2, 112)
	EXPAND(0x08, 0xff, X2, X0, 128)
	EXPAND(0x08, 0xaa, X0, X2, 144)
	EXPAND(0x10, 0xff, X2, X0, 160)
	EXPAND(0x10, 0xaa, X0, X2, 176)
	EXPAND(0x20, 0xff, X2, X0, 192)
	EXPAND(0x20, 0xaa, X0, X2, 208)
	EXPAND(0x40, 0xff, X2, X0, 224)

	MOVQ 32(AX), DI
	MOVQ 40(AX), SI
	BSWAPQ DI
	BSWAPQ SI
	MOVOU bswapMask<>(SB), X9

blocks:
	COUNTER(X1)
	COUNTER(X2)
	COUNTER(X3)
	COUNTER(X4)
	COUNTER(X5)
	COUNTER(X6)
	COUNTER(X7)
	COUNTER(X8)

	ROUND(PXOR, 0)
	ROUND(AESENC, 16)
	ROUND(AESENC, 32)
	ROUND(AESENC, 48)
	ROUND(AESENC, 64)
	ROUND(AESENC, 80)
	ROUND(AESENC, 96)
	ROUND(AESENC, 112)
	ROUND(AESENC, 128)
	ROUND(AESENC, 144)
	ROUND(AESENC, 160)
	ROUND(AESENC, 176)
	ROUND(AESENC, 192)
	ROUND(AESENC, 208)
	ROUND(AESENCLAST, 224)

	MOVOU X1, 0(DX)
	MOVOU X2, 16(DX)
	MOVOU X3, 32(DX)
	MOVOU X4, 48(DX)
	MOVOU X5, 64(DX)
	MOVOU X6, 80(DX)
	MOVOU X7, 96(DX)
	MOVOU X8, 112(DX)
	ADDQ $128, DX
	DECQ CX
	JNZ blocks

	// Erase the packet's expanded schedule before returning.
	PXOR X0, X0
	MOVQ $240, AX
wipe:
	SUBQ $16, AX
	MOVOU X0, (SP)(AX*1)
	JNZ wipe
	RET
