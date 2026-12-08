/**
 * p256 precompile (0x…1011) — retirement assertion.
 *
 * The p256 precompile is retired in favour of the EIP-7951 P256VERIFY precompile
 * at 0x…100: verify unconditionally reverts with "p256 precompile is retired",
 * followed by a pointer to 0x…100. Like the oracle and authz precompiles it
 * returns REAL Error(string) revert data, so the reason is visible directly in
 * eth_call errors — this spec pins that too. The input is a valid signature, so
 * the revert is the retirement rather than a rejection.
 *
 * One ordering nuance: the non-payable check runs BEFORE the retirement
 * revert, so a value-bearing call reverts WITHOUT the retirement reason.
 */
import { ethers } from 'ethers';
import { expect } from 'chai';
import { seiRpc, rawSei } from '../utils/chainUtils';
import { EvmAccount } from '../utils/evmUtils';
import {
    PRECOMPILE_ADDRESSES,
    PRECOMPILE_CALLER_ABI,
    precompileInterface,
    getVmError,
} from '../utils/precompileUtils';
import { readRuntimeState, RuntimeState } from '../utils/testUtils';

const RETIRED = /p256 precompile is retired/;

/** CallP256Verify from go-ethereum's core/vm/testdata/precompiles/p256Verify.json. */
const VALID_SIGNATURE =
    '0x4cee90eb86eaa050036147a12d49004b6b9c72bd725d39d4785011fe190f0b4da73bd4903f0ce3b639bbbf6e8e80d16931ff4bcf5993d58468e8fb19086e8cac36dbcd03009df8c59286b162af3bd7fcc0450c9aa81be5d10d312af6c66b1d604aebd3099c618202fcfe16ae7770b0c49ab5eadf74b754204a3bb6060e44eff37618b065f9832de4ca6ca971a7a1adc826d0f7c00181a5fb2ddf79ae00b4e10e';

describe('p256 precompile (0x1011)', function () {
    this.timeout(120 * 1000);

    const provider = seiRpc();
    const p256Iface = precompileInterface('p256');
    const verifyData = p256Iface.encodeFunctionData('verify', [VALID_SIGNATURE]);

    let runtime: RuntimeState;
    let admin: EvmAccount;

    const expectRetired = async (data: string, to: string = PRECOMPILE_ADDRESSES.p256) => {
        const envelope = await rawSei('eth_call', [{ to, data }, 'latest']);
        expect(envelope.error, 'retired method must revert').to.not.equal(undefined);
        expect(envelope.error!.message, 'retirement reason surfaces in eth_call').to.match(RETIRED);
    };

    before(() => {
        runtime = readRuntimeState();
        admin = EvmAccount.fromMnemonic(runtime.funded.adminMnemonic, provider);
    });

    describe('error handling (retirement)', () => {
        it('verify reverts with the retirement reason', async () => {
            await expectRetired(verifyData);
        });

        it('a value-bearing call reverts on the non-payable check, without the retirement reason', async () => {
            const envelope = await rawSei('eth_call', [
                {
                    from: admin.address,
                    to: PRECOMPILE_ADDRESSES.p256,
                    data: verifyData,
                    value: '0x1',
                },
                'latest',
            ]);
            expect(envelope.error, 'value-bearing call must revert').to.not.equal(undefined);
            expect(envelope.error!.message).to.match(/execution reverted|revert/i);
            expect(
                envelope.error!.message,
                'the non-payable check fires before the retirement revert',
            ).to.not.match(RETIRED);
        });

        it('a mined tx fails with the retirement reason in its VmError', async () => {
            const tx = await admin.wallet.sendTransaction({
                to: PRECOMPILE_ADDRESSES.p256,
                data: verifyData,
                gasLimit: 200_000,
            });
            const receipt = await tx.wait().catch((e: any) => e.receipt);
            expect(receipt.status, 'tx must fail').to.equal(0);
            expect(await getVmError(receipt.hash)).to.match(RETIRED);
        });
    });

    describe('dispatch semantics (via PrecompileCaller)', () => {
        it('the retirement reason bubbles through CALL, STATICCALL and DELEGATECALL', async () => {
            const callerIface = new ethers.Interface(PRECOMPILE_CALLER_ABI as unknown as string[]);
            for (const fn of ['callTarget', 'staticcallTarget', 'delegatecallTarget']) {
                await expectRetired(
                    callerIface.encodeFunctionData(fn, [PRECOMPILE_ADDRESSES.p256, verifyData]),
                    runtime.contracts.precompileCaller,
                );
            }
        });
    });
});
