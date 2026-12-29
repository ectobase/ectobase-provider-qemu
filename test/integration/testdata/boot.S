# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0

# SeaBIOS passes the boot disk in DL. Leave evidence on that disk only.
.code16
.global _start
_start:
    cli
    xor %ax,%ax
    mov %ax,%ss
    mov $0x7c00,%sp
    mov %ax,%ds
    mov %ax,%es
    push %dx
# COM1, 115200 baud, 8N1 with receive and transmit FIFOs enabled.
    mov $0x3fb,%dx
    mov $0x80,%al
    out %al,%dx
    mov $0x3f8,%dx
    mov $1,%al
    out %al,%dx
    inc %dx
    xor %al,%al
    out %al,%dx
    mov $0x3fb,%dx
    mov $3,%al
    out %al,%dx
    dec %dx
    mov $0xc7,%al
    out %al,%dx
# Publish the marker only after clearing the UART's receive FIFO.
    pop %dx
    sti
    mov $marker,%bx
    mov $0x0301,%ax
    mov $2,%cx
    xor %dh,%dh
    int $0x13
    cli
receive:
    mov $0x3fd,%dx
    in %dx,%al
    and $0x21,%al
    cmp $0x21,%al
    jne receive
    mov $0x3f8,%dx
    in %dx,%al
    out %al,%dx
    jmp receive
marker:
    .ascii "QEMU booted"
.org 510
.word 0xaa55
