ENTRY(_start)

SECTIONS {
    . = 0x1000;
    .text : {
        KEEP(*(.text.entry))
        *(.text .text.*)
    }
    .rodata : ALIGN(8) {
        *(.rodata .rodata.*)
        *(.srodata .srodata.*)
        . = ALIGN(4);
    }

    /*
     * Stateless RV64IM verifiers execute from read-only code memory [0x1000, 0x21000)
     * with stack-only mutable state under [0x24000, 0x400000). Reject any writable
     * global sections (.data/.sdata/.bss/.sbss) at link time.
     */
    .data : {
        *(.data .data.*)
    }
    .sdata : {
        *(.sdata .sdata.*)
    }
    .bss : {
        *(.bss .bss.*)
        *(COMMON)
    }
    .sbss : {
        *(.sbss .sbss.*)
    }
    ASSERT(SIZEOF(.bss) + SIZEOF(.sbss) + SIZEOF(.data) + SIZEOF(.sdata) == 0,
           "mutable globals unsupported in stateless RV64IM verifier; use stack-only state")
    ASSERT(. <= 0x21000, "code + rodata exceeds RV64IM code region [0x1000, 0x21000)")

    /DISCARD/ : {
        *(.eh_frame*)
        *(.comment*)
        *(.riscv.attributes*)
    }
}
