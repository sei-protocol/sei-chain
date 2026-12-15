/**
 * pointerview precompile (0x…100A) — pointer registry lookups.
 *
 * Native lookups never revert: an unregistered (or garbage) denom returns the
 * tuple (0x0, 0, false). Every native case below uses an unregistered denom,
 * because pointers can no longer be created and a devnet therefore has none to
 * look up. The CW20, CW721 and CW1155 lookups are retired: each reverts with
 * REAL Error(string) revert data, so the reason is visible in eth_call errors.
 */
import { ethers } from 'ethers';
import { expect } from 'chai';
import { seiRpc, rawSei } from '../utils/chainUtils';
import { EvmAccount } from '../utils/evmUtils';
import {
    PRECOMPILE_ADDRESSES,
    PRECOMPILE_CALLER_ABI,
    precompileContract,
    precompileInterface,
    callerContract,
} from '../utils/precompileUtils';
import { readRuntimeState, RuntimeState } from '../utils/testUtils';
import { ZERO_ADDRESS } from '../utils/constants';

const UNREGISTERED_DENOM = 'factory/sei1nonexistent/nope';

const CW_POINTER_RETIRED = /pointers to and from CW20, CW721 and CW1155 contracts are retired/;

describe('pointerview precompile (0x100A)', function () {
    this.timeout(120 * 1000);

    const provider = seiRpc();
    const viewIface = precompileInterface('pointerview');
    const cwLookups: Record<string, string> = {
        getCW20Pointer: viewIface.encodeFunctionData('getCW20Pointer', ['sei1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq']),
        getCW721Pointer: viewIface.encodeFunctionData('getCW721Pointer', ['complete garbage — not even bech32']),
        getCW1155Pointer: viewIface.encodeFunctionData('getCW1155Pointer', ['']),
    };

    let runtime: RuntimeState;
    let admin: EvmAccount;
    let pointerview: ethers.Contract;
    let caller: ethers.Contract;

    const expectCWPointerRetired = async (data: string, to: string = PRECOMPILE_ADDRESSES.pointerview) => {
        const envelope = await rawSei('eth_call', [{ to, data }, 'latest']);
        expect(envelope.error, 'retired lookup must revert').to.not.equal(undefined);
        expect(envelope.error!.message, 'retirement reason surfaces in eth_call').to.match(CW_POINTER_RETIRED);
    };

    before(async () => {
        runtime = readRuntimeState();
        admin = EvmAccount.fromMnemonic(runtime.funded.adminMnemonic, provider);
        pointerview = precompileContract('pointerview', provider);
        caller = callerContract(runtime, admin.wallet);
    });

    describe('happy path & state parity', () => {
        it('an unregistered native lookup returns (0x0, 0, false) without reverting', async () => {
            const [addr, version, exists] = await pointerview.getNativePointer(UNREGISTERED_DENOM);
            expect(exists, 'getNativePointer exists flag').to.equal(false);
            expect(addr, 'getNativePointer address').to.equal(ZERO_ADDRESS);
            expect(version, 'getNativePointer version').to.equal(0n);
        });
    });

    describe('error handling', () => {
        it('rejects value (non-payable)', async () => {
            const envelope = await rawSei('eth_call', [
                {
                    from: admin.address,
                    to: PRECOMPILE_ADDRESSES.pointerview,
                    data: viewIface.encodeFunctionData('getNativePointer', [UNREGISTERED_DENOM]),
                    value: '0x1',
                },
                'latest',
            ]);
            expect(envelope.error, 'value-bearing call must revert').to.not.equal(undefined);
            expect(envelope.error!.message).to.match(/execution reverted|revert/i);
        });

        for (const [method, data] of Object.entries(cwLookups)) {
            it(`${method} reverts with the retirement reason`, async () => {
                await expectCWPointerRetired(data);
            });
        }
    });

    describe('dispatch semantics (via PrecompileCaller)', () => {
        it('responds through a real CALL, under STATICCALL and under DELEGATECALL', async () => {
            // pointerview has neither a readOnly nor a delegatecall guard —
            // all three dispatch paths return the same tuple (unlike staking
            // and distribution, whose views reject DELEGATECALL).
            const data = viewIface.encodeFunctionData('getNativePointer', [UNREGISTERED_DENOM]);
            const [viaCall, viaStatic, viaDelegate] = await Promise.all([
                caller.callTarget.staticCall(PRECOMPILE_ADDRESSES.pointerview, data),
                caller.staticcallTarget.staticCall(PRECOMPILE_ADDRESSES.pointerview, data),
                caller.delegatecallTarget.staticCall(PRECOMPILE_ADDRESSES.pointerview, data),
            ]);
            expect(viaStatic).to.equal(viaCall);
            expect(viaDelegate).to.equal(viaCall);
            const [addr, , exists] = viewIface.decodeFunctionResult('getNativePointer', viaCall);
            expect(exists).to.equal(false);
            expect(addr).to.equal(ZERO_ADDRESS);
        });

        it('the CW lookup retirement reason bubbles through CALL, STATICCALL and DELEGATECALL', async () => {
            const callerIface = new ethers.Interface(PRECOMPILE_CALLER_ABI as unknown as string[]);
            for (const fn of ['callTarget', 'staticcallTarget', 'delegatecallTarget']) {
                await expectCWPointerRetired(
                    callerIface.encodeFunctionData(fn, [PRECOMPILE_ADDRESSES.pointerview, cwLookups.getCW20Pointer]),
                    runtime.contracts.precompileCaller,
                );
            }
        });
    });
});
